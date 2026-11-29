package source

// A reader for MySQL's binary log, so a restore test can replay it without
// mysqlbinlog, which the official MySQL images no longer include. It writes
// what mysqlbinlog would for a replay: row changes as BINLOG statements the
// server applies itself, and table changes (and anything else logged as a
// statement) as SQL with the session settings it ran with.

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Binary log event types this reader acts on.
const (
	evQuery          = 2
	evIntvar         = 5
	evRand           = 13
	evUserVar        = 14
	evFormatDesc     = 15
	evXID            = 16
	evTableMap       = 19
	evWriteRowsV1    = 23
	evUpdateRowsV1   = 24
	evDeleteRowsV1   = 25
	evWriteRowsV2    = 30
	evUpdateRowsV2   = 31
	evDeleteRowsV2   = 32
	evPartialUpdate  = 39
	evTransactionPay = 40
)

const binlogHeaderLen = 19

var binlogMagic = []byte{0xfe, 'b', 'i', 'n'}

func isRowsEvent(t byte) bool {
	switch t {
	case evWriteRowsV1, evUpdateRowsV1, evDeleteRowsV1, evWriteRowsV2, evUpdateRowsV2, evDeleteRowsV2, evPartialUpdate:
		return true
	}
	return false
}

// BinlogReplay says what to replay.
type BinlogReplay struct {
	Database string    // only changes to this database
	StartPos int64     // offset in the first file to start at (0: its start)
	Stop     time.Time // stop at the first event at or after this (zero: replay all)
}

// BinlogToSQL writes SQL that replays the binary log files, in order, into
// out. It returns how many changes (statements and row events) it wrote.
func BinlogToSQL(paths []string, out io.Writer, o BinlogReplay) (int, error) {
	w := &binlogSQL{w: bufio.NewWriterSize(out, 1<<20), o: o}
	w.printf("/*!80026 SET @@SESSION.PSEUDO_REPLICA_MODE=1*/;\nDELIMITER /*!*/;\n")
	for i, p := range paths {
		start := int64(len(binlogMagic))
		if i == 0 && o.StartPos > start {
			start = o.StartPos
		}
		if err := w.file(p, start); err != nil {
			return w.n, fmt.Errorf("%s: %w", p, err)
		}
		if w.stopped {
			break
		}
	}
	w.printf("DELIMITER ;\n")
	if w.err != nil {
		return w.n, w.err
	}
	return w.n, w.w.Flush()
}

type binlogSQL struct {
	w       *bufio.Writer
	o       BinlogReplay
	err     error
	n       int
	stopped bool
	// From the file's format description.
	checksum   bool
	postHeader []byte
	tables     map[uint64]bool // table IDs in the database
	pending    [][]byte        // table maps and row events of the statement being read
	hasRows    bool
}

func (w *binlogSQL) printf(format string, a ...any) {
	if w.err == nil {
		_, w.err = fmt.Fprintf(w.w, format, a...)
	}
}

func (w *binlogSQL) file(path string, start int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	magic := make([]byte, len(binlogMagic))
	if _, err := io.ReadFull(r, magic); err != nil || !bytes.Equal(magic, binlogMagic) {
		return errors.New("not a MySQL binary log file")
	}
	w.tables, w.pending, w.hasRows = map[uint64]bool{}, nil, false
	pos := int64(len(binlogMagic))
	for {
		head := make([]byte, binlogHeaderLen)
		if _, err := io.ReadFull(r, head); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("at %d: %w", pos, err)
		}
		size := int64(binary.LittleEndian.Uint32(head[9:13]))
		if size < binlogHeaderLen || size > 1<<30 {
			return fmt.Errorf("at %d: event of %d bytes", pos, size)
		}
		ev := make([]byte, size)
		copy(ev, head)
		if _, err := io.ReadFull(r, ev[binlogHeaderLen:]); err != nil {
			return fmt.Errorf("at %d: %w", pos, err)
		}
		if ev[4] == evFormatDesc {
			if err := w.formatDesc(ev); err != nil {
				return err
			}
		} else if pos >= start {
			if err := w.event(ev, w.checksum); err != nil {
				return fmt.Errorf("at %d: %w", pos, err)
			}
			if w.stopped {
				return nil
			}
		}
		pos += size
	}
}

// formatDesc reads a file's format description and passes it on, as the
// server needs it before any BINLOG statement.
func (w *binlogSQL) formatDesc(ev []byte) error {
	body := ev[binlogHeaderLen:]
	if len(body) < 2+50+4+1+5 {
		return errors.New("short format description event")
	}
	alg := body[len(body)-5]
	w.checksum = alg == 1
	end := len(body) - 5
	w.postHeader = append([]byte(nil), body[2+50+4+1:end]...)
	w.binlog([][]byte{ev})
	return nil
}

func (w *binlogSQL) phl(t byte, def int) int {
	if int(t) >= 1 && int(t) <= len(w.postHeader) {
		return int(w.postHeader[t-1])
	}
	return def
}

// event handles one event; sum says whether it ends with a checksum.
func (w *binlogSQL) event(ev []byte, sum bool) error {
	t := ev[4]
	ts := int64(binary.LittleEndian.Uint32(ev[0:4]))
	if !w.o.Stop.IsZero() && ts > 0 && ts >= w.o.Stop.Unix() {
		w.stopped = true
		return nil
	}
	body := ev[binlogHeaderLen:]
	if sum {
		if len(body) < 4 {
			return errors.New("short event")
		}
		body = body[:len(body)-4]
	}
	switch {
	case t == evQuery:
		return w.query(ts, body)
	case t == evXID:
		w.flushRows()
		w.printf("COMMIT/*!*/;\n")
	case t == evIntvar:
		if len(body) >= 9 {
			name := map[byte]string{1: "LAST_INSERT_ID", 2: "INSERT_ID"}[body[0]]
			if name != "" {
				w.printf("SET %s=%d/*!*/;\n", name, binary.LittleEndian.Uint64(body[1:9]))
			}
		}
	case t == evRand:
		if len(body) >= 16 {
			w.printf("SET @@RAND_SEED1=%d, @@RAND_SEED2=%d/*!*/;\n", binary.LittleEndian.Uint64(body[0:8]), binary.LittleEndian.Uint64(body[8:16]))
		}
	case t == evUserVar:
		return errors.New("the binary log has changes logged as statements that use variables; set binlog_format=ROW on the database server")
	case t == evTableMap:
		id, db, err := w.tableMap(body)
		if err != nil {
			return err
		}
		if db == w.o.Database {
			w.tables[id] = true
			w.pending = append(w.pending, w.withSum(ev, sum))
		} else {
			delete(w.tables, id)
		}
	case isRowsEvent(t):
		idLen := 6
		if w.phl(t, 10) == 6 { // servers before 5.1.4 used 4-byte table IDs
			idLen = 4
		}
		if len(body) < idLen+2 {
			return errors.New("short row event")
		}
		id := readUint(body[:idLen])
		flags := binary.LittleEndian.Uint16(body[idLen : idLen+2])
		if w.tables[id] {
			w.pending = append(w.pending, w.withSum(ev, sum))
			w.hasRows = true
			w.n++
		}
		if flags&1 != 0 { // the statement's last row event
			w.flushRows()
		}
	case t == evTransactionPay:
		return w.payload(body)
	}
	return nil
}

// withSum returns the event as it was read, with a checksum if the file
// uses them (events inside a compressed transaction come without one).
func (w *binlogSQL) withSum(ev []byte, has bool) []byte {
	if has || !w.checksum {
		return ev
	}
	out := make([]byte, len(ev)+4)
	copy(out, ev)
	binary.LittleEndian.PutUint32(out[9:13], uint32(len(out)))
	binary.LittleEndian.PutUint32(out[len(ev):], crc32.ChecksumIEEE(out[:len(ev)]))
	return out
}

func readUint(b []byte) uint64 {
	var v uint64
	for i := len(b) - 1; i >= 0; i-- {
		v = v<<8 | uint64(b[i])
	}
	return v
}

func (w *binlogSQL) tableMap(body []byte) (uint64, string, error) {
	ph := w.phl(evTableMap, 8)
	idLen := 6
	if ph == 6 {
		idLen = 4
	}
	if len(body) < ph+1 {
		return 0, "", errors.New("short table map event")
	}
	id := readUint(body[:idLen])
	n := int(body[ph])
	if len(body) < ph+1+n {
		return 0, "", errors.New("short table map event")
	}
	return id, string(body[ph+1 : ph+1+n]), nil
}

func (w *binlogSQL) flushRows() {
	if w.hasRows {
		w.binlog(w.pending)
	}
	w.pending, w.hasRows = nil, false
}

// binlog writes events as one BINLOG statement.
func (w *binlogSQL) binlog(evs [][]byte) {
	var raw []byte
	for _, e := range evs {
		raw = append(raw, e...)
	}
	enc := base64.StdEncoding.EncodeToString(raw)
	var b strings.Builder
	b.WriteString("BINLOG '\n")
	for len(enc) > 76 {
		b.WriteString(enc[:76])
		b.WriteByte('\n')
		enc = enc[76:]
	}
	b.WriteString(enc)
	b.WriteString("\n'/*!*/;\n")
	w.printf("%s", b.String())
}

// queryVars are the session settings a statement ran with.
type queryVars struct {
	sqlMode  *uint64
	charset  *[3]uint16
	timeZone string
}

// parseQueryVars reads a query event's status variables, as far as it knows
// their lengths.
func parseQueryVars(b []byte) queryVars {
	var v queryVars
	for i := 0; i < len(b); {
		code := b[i]
		i++
		need := func(n int) bool { return i+n <= len(b) }
		switch code {
		case 0, 3, 10: // flags2, auto-increment, master data written
			i += 4
		case 1:
			if !need(8) {
				return v
			}
			m := binary.LittleEndian.Uint64(b[i:])
			v.sqlMode = &m
			i += 8
		case 2: // old catalog: length, name, NUL
			if !need(1) {
				return v
			}
			i += 1 + int(b[i]) + 1
		case 4:
			if !need(6) {
				return v
			}
			v.charset = &[3]uint16{binary.LittleEndian.Uint16(b[i:]), binary.LittleEndian.Uint16(b[i+2:]), binary.LittleEndian.Uint16(b[i+4:])}
			i += 6
		case 5:
			if !need(1) || !need(1+int(b[i])) {
				return v
			}
			v.timeZone = string(b[i+1 : i+1+int(b[i])])
			i += 1 + int(b[i])
		case 6:
			if !need(1) {
				return v
			}
			i += 1 + int(b[i])
		case 7, 8, 18:
			i += 2
		case 9, 17:
			i += 8
		case 11: // invoker: user, host
			for k := 0; k < 2; k++ {
				if !need(1) {
					return v
				}
				i += 1 + int(b[i])
			}
		case 12: // updated databases: count, NUL-terminated names
			if !need(1) {
				return v
			}
			n := int(b[i])
			i++
			if n != 254 {
				for k := 0; k < n && i < len(b); k++ {
					for i < len(b) && b[i] != 0 {
						i++
					}
					i++
				}
			}
		case 13:
			i += 3
		case 16, 19, 20:
			i++
		default:
			return v // a code this reader doesn't know: the rest is unread
		}
	}
	return v
}

func (w *binlogSQL) query(ts int64, body []byte) error {
	ph := w.phl(evQuery, 13)
	if len(body) < ph || ph < 13 {
		return errors.New("short query event")
	}
	dbLen := int(body[8])
	varsLen := int(binary.LittleEndian.Uint16(body[11:13]))
	if len(body) < ph+varsLen+dbLen+1 {
		return errors.New("short query event")
	}
	vars := parseQueryVars(body[ph : ph+varsLen])
	db := string(body[ph+varsLen : ph+varsLen+dbLen])
	q := string(body[ph+varsLen+dbLen+1:])
	switch strings.ToUpper(strings.TrimSpace(q)) {
	case "BEGIN", "XA START":
		w.flushRows()
		w.printf("BEGIN/*!*/;\n")
		return nil
	case "COMMIT":
		w.flushRows()
		w.printf("COMMIT/*!*/;\n")
		return nil
	case "ROLLBACK":
		w.flushRows()
		w.printf("ROLLBACK/*!*/;\n")
		return nil
	}
	if db != w.o.Database {
		return nil
	}
	w.flushRows()
	w.printf("SET TIMESTAMP=%d/*!*/;\n", ts)
	if vars.sqlMode != nil {
		w.printf("SET @@session.sql_mode=%d/*!*/;\n", *vars.sqlMode)
	}
	if vars.charset != nil {
		c := vars.charset
		w.printf("SET @@session.character_set_client=%d,@@session.collation_connection=%d,@@session.collation_server=%d/*!*/;\n", c[0], c[1], c[2])
	}
	if vars.timeZone != "" {
		w.printf("SET @@session.time_zone='%s'/*!*/;\n", strings.ReplaceAll(vars.timeZone, "'", "''"))
	}
	w.printf("use `%s`/*!*/;\n%s\n/*!*/;\n", strings.ReplaceAll(db, "`", "``"), q)
	w.n++
	return nil
}

// netInt reads a length-encoded integer.
func netInt(b []byte) (uint64, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("short integer")
	}
	switch c := b[0]; {
	case c < 251:
		return uint64(c), 1, nil
	case c == 252 && len(b) >= 3:
		return uint64(binary.LittleEndian.Uint16(b[1:])), 3, nil
	case c == 253 && len(b) >= 4:
		return uint64(b[1]) | uint64(b[2])<<8 | uint64(b[3])<<16, 4, nil
	case c == 254 && len(b) >= 9:
		return binary.LittleEndian.Uint64(b[1:]), 9, nil
	}
	return 0, 0, errors.New("bad length-encoded integer")
}

// payload replays the events of a compressed transaction
// (binlog_transaction_compression).
func (w *binlogSQL) payload(body []byte) error {
	var size, comp uint64 = 0, 255
	i := 0
	for {
		t, n, err := netInt(body[i:])
		if err != nil {
			return err
		}
		i += n
		if t == 0 {
			break
		}
		l, n, err := netInt(body[i:])
		if err != nil {
			return err
		}
		i += n
		if i+int(l) > len(body) {
			return errors.New("short transaction payload")
		}
		val, _, err := netInt(body[i : i+int(l)])
		if err != nil {
			return err
		}
		switch t {
		case 1:
			size = val
		case 2:
			comp = val
		}
		i += int(l)
	}
	data := body[i:]
	if size > 0 && int(size) <= len(data) {
		data = data[:size]
	}
	if comp == 0 {
		d, err := zstd.NewReader(nil)
		if err != nil {
			return err
		}
		defer d.Close()
		if data, err = d.DecodeAll(data, nil); err != nil {
			return fmt.Errorf("decompressing a transaction: %w", err)
		}
	} else if comp != 255 {
		return fmt.Errorf("a transaction compressed in an unknown way (%d)", comp)
	}
	for len(data) >= binlogHeaderLen {
		n := int(binary.LittleEndian.Uint32(data[9:13]))
		if n < binlogHeaderLen || n > len(data) {
			return errors.New("bad event inside a compressed transaction")
		}
		if err := w.event(data[:n], false); err != nil {
			return err
		}
		if w.stopped {
			return nil
		}
		data = data[n:]
	}
	return nil
}
