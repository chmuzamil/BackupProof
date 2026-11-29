package source

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// binlogBuilder writes a small binary log file with checksums, the way
// MySQL 8 does.
type binlogBuilder struct {
	buf bytes.Buffer
	pos uint32
}

func newBinlog() *binlogBuilder {
	b := &binlogBuilder{}
	b.buf.Write(binlogMagic)
	b.pos = 4
	return b
}

func rawEvent(ts uint32, typ byte, body []byte, sum bool) []byte {
	size := binlogHeaderLen + len(body)
	if sum {
		size += 4
	}
	ev := make([]byte, binlogHeaderLen, size)
	binary.LittleEndian.PutUint32(ev[0:], ts)
	ev[4] = typ
	binary.LittleEndian.PutUint32(ev[5:], 1)
	binary.LittleEndian.PutUint32(ev[9:], uint32(size))
	ev = append(ev, body...)
	if sum {
		ev = binary.LittleEndian.AppendUint32(ev, crc32.ChecksumIEEE(ev))
	}
	return ev
}

func (b *binlogBuilder) add(ts uint32, typ byte, body []byte) uint32 {
	ev := rawEvent(ts, typ, body, true)
	b.pos += uint32(len(ev))
	binary.LittleEndian.PutUint32(ev[13:], b.pos)
	binary.LittleEndian.PutUint32(ev[len(ev)-4:], crc32.ChecksumIEEE(ev[:len(ev)-4]))
	b.buf.Write(ev)
	return b.pos
}

func (b *binlogBuilder) fde(ts uint32) {
	body := binary.LittleEndian.AppendUint16(nil, 4)
	ver := make([]byte, 50)
	copy(ver, "8.4.3")
	body = append(body, ver...)
	body = binary.LittleEndian.AppendUint32(body, ts)
	body = append(body, binlogHeaderLen)
	ph := make([]byte, 41)
	ph[evQuery-1], ph[evTableMap-1], ph[evWriteRowsV2-1] = 13, 8, 10
	body = append(body, ph...)
	body = append(body, 1) // CRC32
	b.add(ts, evFormatDesc, body)
}

func queryBody(db, q string) []byte {
	vars := []byte{1}
	vars = binary.LittleEndian.AppendUint64(vars, 1168113696) // sql_mode
	vars = append(vars, 4)
	vars = binary.LittleEndian.AppendUint16(vars, 255)
	vars = binary.LittleEndian.AppendUint16(vars, 255)
	vars = binary.LittleEndian.AppendUint16(vars, 255)
	body := make([]byte, 13)
	body[8] = byte(len(db))
	binary.LittleEndian.PutUint16(body[11:], uint16(len(vars)))
	body = append(body, vars...)
	body = append(body, db...)
	body = append(body, 0)
	return append(body, q...)
}

func tableMapBody(id uint64, db, table string) []byte {
	body := make([]byte, 8)
	for i := 0; i < 6; i++ {
		body[i] = byte(id >> (8 * i))
	}
	body = append(body, byte(len(db)))
	body = append(body, db...)
	body = append(body, 0, byte(len(table)))
	body = append(body, table...)
	return append(body, 0, 1, 3, 0) // one INT column
}

func rowsBody(id uint64, last bool) []byte {
	body := make([]byte, 10)
	for i := 0; i < 6; i++ {
		body[i] = byte(id >> (8 * i))
	}
	if last {
		body[6] = 1
	}
	body[8] = 2 // no extra data
	return append(body, 1, 0xff, 0, 7, 0, 0, 0)
}

func xidBody() []byte { return binary.LittleEndian.AppendUint64(nil, 42) }

func TestBinlogToSQL(t *testing.T) {
	b := newBinlog()
	b.fde(1000)
	b.add(1001, evQuery, queryBody("shop", "CREATE TABLE orders (id int primary key)"))
	start := b.pos
	b.add(1002, evQuery, queryBody("shop", "BEGIN"))
	b.add(1002, evTableMap, tableMapBody(91, "shop", "orders"))
	b.add(1002, evWriteRowsV2, rowsBody(91, true))
	b.add(1002, evXID, xidBody())
	// Another database's change isn't replayed.
	b.add(1003, evQuery, queryBody("other", "BEGIN"))
	b.add(1003, evTableMap, tableMapBody(92, "other", "t"))
	b.add(1003, evWriteRowsV2, rowsBody(92, true))
	b.add(1003, evXID, xidBody())
	b.add(1003, evQuery, queryBody("other", "DROP TABLE t"))
	// A change after the moment to stop at.
	b.add(2000, evQuery, queryBody("shop", "DROP TABLE orders"))
	dir := t.TempDir()
	path := filepath.Join(dir, "binlog.000001")
	if err := os.WriteFile(path, b.buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	n, err := BinlogToSQL([]string{path}, &out, BinlogReplay{Database: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	sql := out.String()
	for _, want := range []string{"DELIMITER /*!*/;", "CREATE TABLE orders", "SET @@session.sql_mode=1168113696", "use `shop`", "BINLOG '", "COMMIT/*!*/;", "DROP TABLE orders"} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q in:\n%s", want, sql)
		}
	}
	if strings.Contains(sql, "DROP TABLE t") {
		t.Error("replayed another database's change")
	}
	if n != 3 {
		t.Errorf("%d changes, want 3", n)
	}
	// The row change is the server's own event, checksum and all.
	if got := strings.Count(sql, "BINLOG '"); got != 2 {
		t.Errorf("%d BINLOG statements (format description and one row change), want 2", got)
	}
	blk := sql[strings.LastIndex(sql, "BINLOG '")+len("BINLOG '\n"):]
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blk[:strings.Index(blk, "'")], "\n", ""))
	if err != nil || len(raw) < 2*binlogHeaderLen || raw[4] != evTableMap {
		t.Fatalf("row change block: %v %x", err, raw)
	}

	// From the backup's position, up to a moment.
	out.Reset()
	if _, err := BinlogToSQL([]string{path}, &out, BinlogReplay{Database: "shop", StartPos: int64(start), Stop: time.Unix(1500, 0)}); err != nil {
		t.Fatal(err)
	}
	sql = out.String()
	if strings.Contains(sql, "CREATE TABLE") || strings.Contains(sql, "DROP TABLE orders") || !strings.Contains(sql, "BINLOG '") {
		t.Errorf("start and stop not applied:\n%s", sql)
	}
	if !strings.Contains(sql, "/*!80026 SET @@SESSION.PSEUDO_REPLICA_MODE=1*/;") {
		t.Error("the format description needs replica mode")
	}
}

func TestBinlogCompressedTransaction(t *testing.T) {
	var inner []byte
	inner = append(inner, rawEvent(1002, evTableMap, tableMapBody(91, "shop", "orders"), false)...)
	inner = append(inner, rawEvent(1002, evWriteRowsV2, rowsBody(91, true), false)...)
	inner = append(inner, rawEvent(1002, evXID, xidBody(), false)...)
	enc, _ := zstd.NewWriter(nil)
	comp := enc.EncodeAll(inner, nil)
	field := func(typ byte, v int) []byte {
		val := []byte{byte(v)}
		if v >= 251 {
			val = append([]byte{252}, binary.LittleEndian.AppendUint16(nil, uint16(v))...)
		}
		return append([]byte{typ, byte(len(val))}, val...)
	}
	var body []byte
	body = append(body, field(2, 0)...) // zstd
	body = append(body, field(1, len(comp))...)
	body = append(body, field(3, len(inner))...)
	body = append(body, 0)
	body = append(body, comp...)

	b := newBinlog()
	b.fde(1000)
	b.add(1002, evTransactionPay, body)
	path := filepath.Join(t.TempDir(), "binlog.000002")
	if err := os.WriteFile(path, b.buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	n, err := BinlogToSQL([]string{path}, &out, BinlogReplay{Database: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	sql := out.String()
	if n != 1 || !strings.Contains(sql, "COMMIT/*!*/;") {
		t.Fatalf("%d changes:\n%s", n, sql)
	}
	// Events from inside the transaction get the checksum the file's format
	// description promises.
	blk := sql[strings.LastIndex(sql, "BINLOG '")+len("BINLOG '\n"):]
	raw, _ := base64.StdEncoding.DecodeString(strings.ReplaceAll(blk[:strings.Index(blk, "'")], "\n", ""))
	size := binary.LittleEndian.Uint32(raw[9:13])
	if crc32.ChecksumIEEE(raw[:size-4]) != binary.LittleEndian.Uint32(raw[size-4:size]) {
		t.Error("an event from a compressed transaction has no valid checksum")
	}
}

func TestBinlogRejectsOtherFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	_ = os.WriteFile(path, []byte("not a binlog"), 0o644)
	if _, err := BinlogToSQL([]string{path}, &bytes.Buffer{}, BinlogReplay{Database: "shop"}); err == nil {
		t.Error("read a file that isn't a binary log")
	}
}
