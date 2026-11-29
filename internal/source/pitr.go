package source

// Point-in-time recovery. Between backups, the database's change log
// (PostgreSQL's write-ahead log, MySQL's and MariaDB's binary log) is copied to
// storage every few minutes, so the database can be put back as it was at any
// moment since its oldest kept backup.
//
// A backup records where it sits in the change log; each copy of the change
// log records where it starts and ends. The dashboard checks that the copies
// follow on from each other without a gap, and a restore replays them on top
// of a backup, in a throwaway container, up to the moment asked for.

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chmuzamil/backupproof/internal/engine"
)

// PITR turns on point-in-time recovery for a PostgreSQL (15 or newer) or
// MySQL/MariaDB item.
type PITR struct {
	// EveryMinutes is how often the change log is copied: 5, 15 or 60.
	EveryMinutes int `json:"everyMinutes"`
	// KeepDays is how far back the database can be put back: 7, 14 or 30.
	KeepDays int `json:"keepDays"`
	// Slot is the PostgreSQL replication slot that keeps the change log on
	// the database server until it's copied. The dashboard sets it.
	Slot string `json:"slot,omitempty"`
}

var slotRe = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)

func (p *PITR) validate(kind string) error {
	if kind != "postgres" && kind != "mysql" {
		return errors.New("point-in-time recovery is for PostgreSQL and MySQL/MariaDB items")
	}
	switch p.EveryMinutes {
	case 5, 15, 60:
	default:
		return errors.New("the change log can be saved every 5, 15 or 60 minutes")
	}
	switch p.KeepDays {
	case 7, 14, 30:
	default:
		return errors.New("point-in-time recovery can reach back 7, 14 or 30 days")
	}
	if p.Slot != "" && !slotRe.MatchString(p.Slot) {
		return errors.New("the replication slot name may only use lowercase letters, digits and _")
	}
	return nil
}

// Stream folders for change-log files inside a change-log snapshot.
const (
	WALStreams    = "pg_wal/"
	BinlogStreams = "binlog/"
)

// LogMeta says where a backup, or a copy of the change log, sits in the
// database's change log. Positions are comparable numbers: a PostgreSQL LSN,
// or a MySQL binary log file's number times 2^32 plus the offset in it.
type LogMeta struct {
	Engine string `json:"engine"` // postgres | mysql
	// Chain names one unbroken change log: PostgreSQL's system identifier and
	// timeline, or the binary log's base name. A different chain is a new log.
	Chain     string    `json:"chain"`
	Start     int64     `json:"start"`
	End       int64     `json:"end"`
	StartText string    `json:"startText"`
	EndText   string    `json:"endText"`
	EndTime   time.Time `json:"endTime"` // everything up to here is in it, by the database's clock
	// Files are the change-log files a copy holds, in order.
	Files []string `json:"files,omitempty"`
}

// LogMetaOf reads the change-log position a snapshot recorded, or nil.
func LogMetaOf(meta map[string]any) *LogMeta {
	v, ok := meta["pitr"]
	if !ok || v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m LogMeta
	if json.Unmarshal(b, &m) != nil || m.Engine == "" {
		return nil
	}
	return &m
}

// LogRef is a change-log copy to replay, with the content root its signed
// proof gives.
type LogRef struct {
	SnapshotID string `json:"snapshotId"`
	Root       string `json:"root"`
}

// LogSnapshotName is the name an item's change-log copies are saved under, so
// retention, "latest" and the next backup never take one for a backup.
func LogSnapshotName(sourceName string) string { return sourceName + "#log" }

// LogStart is where a copy of the change log begins: the end of the last one.
type LogStart struct {
	Chain string `json:"chain"`
	Pos   int64  `json:"pos"`
}

// ErrLogGap means part of the change log is gone from the database server
// before it was copied: the database can't be put back to moments in it, and
// the next backup starts the change log again.
var ErrLogGap = errors.New("part of the change log is no longer on the database server")

// --- positions ---------------------------------------------------------------

var lsnRe = regexp.MustCompile(`^([0-9A-Fa-f]{1,8})/([0-9A-Fa-f]{1,8})$`)

// ParseLSN reads a PostgreSQL log sequence number such as "0/3000060".
func ParseLSN(s string) (int64, error) {
	m := lsnRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("not a log position: %q", s)
	}
	hi, _ := strconv.ParseUint(m[1], 16, 32)
	lo, _ := strconv.ParseUint(m[2], 16, 32)
	return int64(hi<<32 | lo), nil
}

// FormatLSN writes a PostgreSQL log sequence number.
func FormatLSN(v int64) string { return fmt.Sprintf("%X/%X", uint64(v)>>32, uint64(v)&0xffffffff) }

var binlogNameRe = regexp.MustCompile(`^([A-Za-z0-9_.-]+)\.(\d{1,9})$`)

// ParseBinlogName splits "binlog.000012" into its base name and number.
func ParseBinlogName(name string) (base string, n int64, ok bool) {
	m := binlogNameRe.FindStringSubmatch(name)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	return m[1], n, err == nil
}

// BinlogPos is a comparable position for an offset in a binary log file.
func BinlogPos(n, offset int64) int64 { return n<<32 | offset }

// BinlogFile is the binary log file name for a position.
func BinlogFile(base string, pos int64) string { return fmt.Sprintf("%s.%06d", base, pos>>32) }

// BinlogOffset is the offset in its file of a position.
func BinlogOffset(pos int64) int64 { return pos & 0xffffffff }

func binlogText(base string, pos int64) string {
	return fmt.Sprintf("%s:%d", BinlogFile(base, pos), BinlogOffset(pos))
}

// epochTime reads seconds since 1970 as the databases print them.
func epochTime(s string) (time.Time, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the database's clock from %q: %w", s, err)
	}
	sec := int64(f)
	return time.Unix(sec, int64((f-float64(sec))*1e9)).UTC().Truncate(time.Millisecond), nil
}

// --- MySQL and MariaDB ----------------------------------------------------------

func mysqlQuery(ctx context.Context, s Spec, q string) (string, error) {
	client, _ := mysqlTools(ctx, s)
	return runOutput(toolCmd(ctx, s, myEnv(s), client, append(myConnArgs(s), "-N", "-B", "-e", q)...))
}

var dumpToolVersionRe = regexp.MustCompile(`Ver (\d+)\.(\d+)\.(\d+)`)

// coordinatesArg is the dump option that writes the binary log position the
// dump was taken at: --source-data from MySQL 8.0.26, --master-data before it
// and in MariaDB.
func coordinatesArg(ctx context.Context, s Spec, tool string) string {
	out, _ := runOutput(toolCmd(ctx, s, nil, tool, "--version"))
	if strings.Contains(out, "MariaDB") || tool == "mariadb-dump" {
		return "--master-data=2"
	}
	if m := dumpToolVersionRe.FindStringSubmatch(out); m != nil {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		c, _ := strconv.Atoi(m[3])
		if a > 8 || (a == 8 && (b > 0 || c >= 26)) {
			return "--source-data=2"
		}
	}
	return "--master-data=2"
}

var coordinatesRe = regexp.MustCompile(`CHANGE (?:MASTER|REPLICATION SOURCE) TO (?:MASTER|SOURCE)_LOG_FILE='([^']+)',\s*(?:MASTER|SOURCE)_LOG_POS=(\d+)`)

// ParseCoordinates reads the binary log position from the start of a dump.
func ParseCoordinates(head string) (base string, pos int64, ok bool) {
	m := coordinatesRe.FindStringSubmatch(head)
	if m == nil {
		return "", 0, false
	}
	base, n, ok := ParseBinlogName(m[1])
	if !ok {
		return "", 0, false
	}
	off, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return base, BinlogPos(n, off), true
}

// headCapture keeps the first max bytes written to it.
type headCapture struct {
	buf []byte
	max int
}

func (h *headCapture) Write(p []byte) (int, error) {
	if room := h.max - len(h.buf); room > 0 {
		h.buf = append(h.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// mysqlBinlogOn reports whether the server keeps a binary log.
func mysqlBinlogOn(ctx context.Context, s Spec) bool {
	out, err := mysqlQuery(ctx, s, "SELECT @@log_bin")
	return err == nil && strings.TrimSpace(out) == "1"
}

type binlogFile struct {
	Name string
	N    int64
	Size int64
}

// ParseBinaryLogs reads SHOW BINARY LOGS output (name, size, and on newer
// servers whether it's encrypted), oldest first.
func ParseBinaryLogs(out string) ([]binlogFile, string, error) {
	var files []binlogFile
	base := ""
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		b, n, ok := ParseBinlogName(f[0])
		size, err := strconv.ParseInt(f[1], 10, 64)
		if !ok || err != nil {
			return nil, "", fmt.Errorf("reading the list of binary logs: unexpected line %q", l)
		}
		if base != "" && b != base {
			return nil, "", fmt.Errorf("the binary logs have two names (%s and %s)", base, b)
		}
		base = b
		files = append(files, binlogFile{Name: f[0], N: n, Size: size})
	}
	if len(files) == 0 {
		return nil, "", errors.New("the database keeps no binary log: turn binary logging on (log_bin in the server settings; MariaDB has it off by default) and restart the database")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].N < files[j].N })
	return files, base, nil
}

// BinlogsToCopy picks the closed files (all but the newest) that hold
// anything from start on. It fails if the file start is in is gone.
func BinlogsToCopy(files []binlogFile, base string, start LogStart) ([]binlogFile, error) {
	if base != start.Chain {
		return nil, fmt.Errorf("%w: the binary log is now called %s, not %s", ErrLogGap, base, start.Chain)
	}
	n, off := start.Pos>>32, BinlogOffset(start.Pos)
	if len(files) == 0 || files[0].N > n {
		return nil, fmt.Errorf("%w: the database already removed %s (its binary logs are kept too briefly, or were reset)", ErrLogGap, BinlogFile(base, start.Pos))
	}
	var out []binlogFile
	for _, f := range files[:len(files)-1] {
		if f.N < n || (f.N == n && f.Size <= off) {
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// headerEvents are what a binary log file starts with before any change.
var headerEvents = map[string]bool{"Format_desc": true, "Previous_gtids": true, "Gtid_list": true, "Binlog_checkpoint": true, "Start_v3": true}

// nothingNew reports whether the database wrote nothing since start: the
// current file is where start is and hasn't grown, or start is the end of the
// file before it and the current one holds only its header.
func nothingNew(ctx context.Context, s Spec, files []binlogFile, start LogStart) bool {
	n, off := start.Pos>>32, BinlogOffset(start.Pos)
	cur := files[len(files)-1]
	if cur.N == n {
		return cur.Size == off
	}
	if cur.N != n+1 || len(files) < 2 || files[len(files)-2].N != n || files[len(files)-2].Size != off {
		return false
	}
	out, err := mysqlQuery(ctx, s, "SHOW BINLOG EVENTS IN '"+cur.Name+"' LIMIT 8")
	if err != nil {
		return false
	}
	return HeaderOnly(out)
}

// HeaderOnly reports whether SHOW BINLOG EVENTS output (name, position,
// event type, …) lists only the events a file starts with.
func HeaderOnly(out string) bool {
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(l, "\t")
		if len(f) < 3 {
			continue
		}
		if !headerEvents[strings.TrimSpace(f[2])] {
			return false
		}
	}
	return true
}

// binlogScript copies one binary log file from the server and prints it.
// Its arguments are the file name and then the connection options.
const binlogScript = `f=$1; shift
d=$(mktemp -d) || exit 1
t=mysqlbinlog; command -v mariadb-binlog >/dev/null 2>&1 && t=mariadb-binlog
"$t" --read-from-remote-server --raw --result-file="$d/" "$@" "$f" 1>&2 && cat "$d/$f"
rc=$?; rm -rf "$d"; exit $rc`

func captureMySQL(ctx context.Context, s Spec, b *engine.Builder, start *LogStart, log engine.Logger) (*LogMeta, error) {
	if start == nil || start.Chain == "" {
		return nil, errors.New("no backup has recorded where the change log starts yet")
	}
	out, err := mysqlQuery(ctx, s, "SHOW BINARY LOGS")
	if err != nil {
		return nil, fmt.Errorf("listing the binary logs (the login needs the REPLICATION CLIENT privilege): %w", err)
	}
	files, base, err := ParseBinaryLogs(out)
	if err != nil {
		return nil, err
	}
	meta := &LogMeta{Engine: "mysql", Chain: base, Start: start.Pos, End: start.Pos, StartText: binlogText(base, start.Pos)}
	clock, err := mysqlQuery(ctx, s, "SELECT UNIX_TIMESTAMP(NOW(6))")
	if err != nil {
		return nil, err
	}
	if meta.EndTime, err = epochTime(clock); err != nil {
		return nil, err
	}
	if base == start.Chain && nothingNew(ctx, s, files, *start) {
		meta.EndText = meta.StartText
		log("nothing new in the change log since %s", meta.StartText)
		return meta, nil
	}
	// Close the current file, so everything written until now is in a file
	// that won't change.
	if _, err := mysqlQuery(ctx, s, "FLUSH BINARY LOGS"); err != nil {
		return nil, fmt.Errorf("closing the current binary log (the login needs the RELOAD privilege): %w", err)
	}
	if out, err = mysqlQuery(ctx, s, "SHOW BINARY LOGS"); err != nil {
		return nil, err
	}
	if files, base, err = ParseBinaryLogs(out); err != nil {
		return nil, err
	}
	todo, err := BinlogsToCopy(files, base, *start)
	if err != nil {
		return nil, err
	}
	dir := ""
	if out, err := mysqlQuery(ctx, s, "SELECT @@log_bin_basename"); err == nil && strings.TrimSpace(out) != "" && strings.TrimSpace(out) != "NULL" {
		dir = path.Dir(strings.TrimSpace(out))
	}
	for _, f := range todo {
		log("copying binary log %s (%d bytes)", f.Name, f.Size)
		if err := copyBinlog(ctx, s, b, dir, f.Name); err != nil {
			return nil, fmt.Errorf("copying %s: %w", f.Name, err)
		}
		meta.Files = append(meta.Files, f.Name)
		meta.End = BinlogPos(f.N, f.Size)
	}
	meta.EndText = binlogText(base, meta.End)
	return meta, nil
}

// copyBinlog copies one closed binary log file. A closed file never changes,
// so it's read straight from the database's data folder: through the
// container, or from this machine's disk. Only a database on another machine
// needs mysqlbinlog (or mariadb-binlog) here.
func copyBinlog(ctx context.Context, s Spec, b *engine.Builder, dataDir, name string) error {
	if !binlogNameRe.MatchString(name) {
		return fmt.Errorf("unexpected binary log name %q", name)
	}
	if dataDir != "" && s.Container != "" {
		_, err := streamCommand(ctx, b, BinlogStreams+name, toolCmd(ctx, s, nil, "cat", path.Join(dataDir, name)))
		return err
	}
	if dataDir != "" && s.Container == "" {
		if f, err := os.Open(filepath.Join(filepath.FromSlash(dataDir), name)); err == nil {
			defer f.Close()
			_, err = b.AddStream(ctx, BinlogStreams+name, f)
			return err
		}
	}
	args := append(myConnArgs(s), "--read-from-remote-server")
	if s.Container != "" {
		_, err := streamCommand(ctx, b, BinlogStreams+name, toolCmd(ctx, s, myEnv(s), "sh", append([]string{"-c", binlogScript, "sh", name}, myConnArgs(s)...)...))
		if err != nil {
			err = fmt.Errorf("%w (the login needs the REPLICATION SLAVE privilege)", err)
		}
		return err
	}
	dir, err := os.MkdirTemp("", "bp-binlog-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	tool := "mysqlbinlog"
	if _, err := exec.LookPath(tool); err != nil {
		tool = "mariadb-binlog"
	}
	if _, err := exec.LookPath(tool); err != nil {
		return errors.New("the database is on another machine and this server has no mysqlbinlog to copy its binary log: install the MySQL or MariaDB client tools here")
	}
	cmd := toolCmd(ctx, s, myEnv(s), tool, append(args, "--raw", "--result-file="+dir+string(os.PathSeparator), name)...)
	if _, err := runOutput(cmd); err != nil {
		return fmt.Errorf("%w (the login needs the REPLICATION SLAVE privilege)", err)
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = b.AddStream(ctx, BinlogStreams+name, f)
	return err
}

// mysqlPITRBase finishes a MySQL backup's change-log position from the
// coordinates at the top of its dump.
func mysqlPITRBase(ctx context.Context, s Spec, head []byte) (*LogMeta, error) {
	base, pos, ok := ParseCoordinates(string(head))
	if !ok {
		return nil, errors.New("the dump doesn't say where in the binary log it was taken")
	}
	clock, err := mysqlQuery(ctx, s, "SELECT UNIX_TIMESTAMP(NOW(6))")
	if err != nil {
		return nil, err
	}
	t, err := epochTime(clock)
	if err != nil {
		return nil, err
	}
	text := binlogText(base, pos)
	return &LogMeta{Engine: "mysql", Chain: base, Start: pos, End: pos, StartText: text, EndText: text, EndTime: t}, nil
}

// --- PostgreSQL ---------------------------------------------------------------

func pgQuery(ctx context.Context, s Spec, q string) (string, error) {
	return runOutput(toolCmd(ctx, s, pgEnv(s), "psql", append(pgConnArgs(s), "-X", "-At", "--no-password", "-d", s.Database, "-c", q)...))
}

func connQuote(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

// pgIdentify opens a replication connection, as pg_basebackup and
// pg_receivewal will, and returns which database cluster and timeline it is.
func pgIdentify(ctx context.Context, s Spec) (string, error) {
	out, err := runOutput(toolCmd(ctx, s, pgEnv(s), "psql", append(pgConnArgs(s), "-X", "-At", "--no-password",
		"-d", "dbname="+connQuote(s.Database)+" replication=database", "-c", "IDENTIFY_SYSTEM")...))
	if err != nil {
		return "", err
	}
	f := strings.Split(strings.TrimSpace(lastLineOf(out)), "|")
	if len(f) < 2 || f[0] == "" || f[1] == "" {
		return "", fmt.Errorf("unexpected answer to IDENTIFY_SYSTEM: %q", out)
	}
	return f[0] + ":" + f[1], nil
}

// pgSlot returns the replication slot's restart position, creating the slot
// (and reserving the change log from now on) if it doesn't exist.
func pgSlot(ctx context.Context, s Spec) (restart string, created bool, err error) {
	slot := s.PITR.Slot
	if !slotRe.MatchString(slot) {
		return "", false, errors.New("this item has no replication slot name; save it again on the dashboard")
	}
	q := "SELECT coalesce(restart_lsn::text,'')||'|'||coalesce(wal_status,'') FROM pg_replication_slots WHERE slot_name='" + slot + "'"
	out, err := pgQuery(ctx, s, q)
	if err != nil {
		return "", false, err
	}
	line := strings.TrimSpace(out)
	lsn, status, _ := strings.Cut(line, "|")
	if line != "" && status == "lost" {
		// max_slot_wal_keep_size let the server remove change log the slot
		// was keeping. Start again; the dashboard sees the gap.
		if _, err := pgQuery(ctx, s, "SELECT pg_drop_replication_slot('"+slot+"')"); err != nil {
			return "", false, err
		}
		line = ""
	}
	if line == "" || lsn == "" {
		if line == "" {
			if _, err := pgQuery(ctx, s, "SELECT pg_create_physical_replication_slot('"+slot+"', true)"); err != nil {
				return "", false, fmt.Errorf("creating replication slot %s (the login needs the REPLICATION attribute): %w", slot, err)
			}
		}
		if out, err = pgQuery(ctx, s, "SELECT coalesce(restart_lsn::text,'') FROM pg_replication_slots WHERE slot_name='"+slot+"'"); err != nil {
			return "", false, err
		}
		lsn, created = strings.TrimSpace(out), true
		if lsn == "" {
			return "", false, fmt.Errorf("replication slot %s doesn't reserve the change log", slot)
		}
	}
	return lsn, created, nil
}

// DropSlot removes an item's replication slot, so the database server stops
// keeping change log for it.
func DropSlot(ctx context.Context, s Spec) error {
	if err := resolveCredentials(ctx, &s); err != nil {
		return err
	}
	if s.PITR == nil || !slotRe.MatchString(s.PITR.Slot) {
		return errors.New("no replication slot to remove")
	}
	_, err := pgQuery(ctx, s, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name='"+s.PITR.Slot+"'")
	return err
}

func pgClock(ctx context.Context, s Spec) (time.Time, error) {
	out, err := pgQuery(ctx, s, "SELECT extract(epoch from clock_timestamp())")
	if err != nil {
		return time.Time{}, err
	}
	return epochTime(out)
}

// pgPITRReady checks a PostgreSQL server can give a backup for
// point-in-time recovery: version 15 or newer, a login that may replicate,
// and the item's replication slot. It says why not otherwise.
func pgPITRReady(ctx context.Context, s Spec, meta map[string]any) (chain string, err error) {
	if v, ok := meta["serverVersionNum"].(int); ok && v < 150000 {
		return "", errors.New("point-in-time recovery needs PostgreSQL 15 or newer")
	}
	chain, err = pgIdentify(ctx, s)
	if err != nil {
		return "", fmt.Errorf("couldn't open a replication connection (give the login the REPLICATION attribute and allow replication connections in pg_hba.conf): %w", err)
	}
	if _, _, err := pgSlot(ctx, s); err != nil {
		return "", err
	}
	return chain, nil
}

var (
	walStartRe = regexp.MustCompile(`write-ahead log start point: ([0-9A-Fa-f]+/[0-9A-Fa-f]+)`)
	walEndRe   = regexp.MustCompile(`write-ahead log end point: ([0-9A-Fa-f]+/[0-9A-Fa-f]+)`)
)

// ParseBasebackupLog reads where in the change log a base backup starts and
// ends from pg_basebackup --verbose.
func ParseBasebackupLog(out string) (start, end int64, err error) {
	ms, me := walStartRe.FindStringSubmatch(out), walEndRe.FindStringSubmatch(out)
	if ms == nil || me == nil {
		return 0, 0, errors.New("pg_basebackup didn't say where in the change log the backup starts and ends")
	}
	if start, err = ParseLSN(ms[1]); err != nil {
		return 0, 0, err
	}
	end, err = ParseLSN(me[1])
	return start, end, err
}

// backupPostgresPhysical copies the whole database server's files with
// pg_basebackup, including the change log it needs, so the backup can be
// started on its own or with later change log replayed on top.
func backupPostgresPhysical(ctx context.Context, s Spec, b *engine.Builder, log engine.Logger, meta map[string]any, chain string) (map[string]any, error) {
	if out, err := pgQuery(ctx, s, "SHOW shared_preload_libraries"); err == nil && strings.TrimSpace(out) != "" {
		meta["preload"] = strings.TrimSpace(out)
	}
	log("copying the PostgreSQL server's files for point-in-time recovery")
	args := append(pgConnArgs(s), "--no-password", "-D", "-", "-Ft", "-X", "fetch", "--checkpoint=fast", "--no-manifest", "-v")
	n, stderr, err := streamCommandLog(ctx, b, "postgres/base.tar", toolCmd(ctx, s, pgEnv(s), "pg_basebackup", args...), nil)
	if err != nil {
		return nil, fmt.Errorf("%w (point-in-time recovery copies the database server's files over a replication connection)", err)
	}
	meta["dumpBytes"] = n
	meta["dumpFormat"] = "pg_basebackup-tar"
	meta["physical"] = true
	start, end, err := ParseBasebackupLog(stderr)
	if err != nil {
		b.Warn("%v, so this backup can be restored, but not to a later moment", err)
		return meta, nil
	}
	t, err := pgClock(ctx, s)
	if err != nil {
		return nil, err
	}
	meta["pitr"] = &LogMeta{Engine: "postgres", Chain: chain, Start: start, End: end, StartText: FormatLSN(start), EndText: FormatLSN(end), EndTime: t}
	return meta, nil
}

var walFileRe = regexp.MustCompile(`^([0-9A-F]{24}(\.partial)?|[0-9A-F]{8}\.history)$`)

// receiveScript streams the change log into a temporary folder in the
// database's container and prints it as a tar file.
const receiveScript = `d=$(mktemp -d) || exit 1
pg_receivewal -D "$d" "$@" 1>&2; rc=$?
if [ $rc -eq 0 ]; then tar -C "$d" -cf - .; rc=$?; fi
rm -rf "$d"; exit $rc`

func capturePostgres(ctx context.Context, s Spec, b *engine.Builder, log engine.Logger) (*LogMeta, error) {
	chain, err := pgIdentify(ctx, s)
	if err != nil {
		return nil, fmt.Errorf("couldn't open a replication connection: %w", err)
	}
	restart, created, err := pgSlot(ctx, s)
	if err != nil {
		return nil, err
	}
	if created {
		log("replication slot %s created; the change log is kept from now on", s.PITR.Slot)
	}
	start, err := ParseLSN(restart)
	if err != nil {
		return nil, err
	}
	out, err := pgQuery(ctx, s, "SELECT pg_current_wal_flush_lsn()::text||'|'||extract(epoch from clock_timestamp())")
	if err != nil {
		return nil, err
	}
	endText, clock, _ := strings.Cut(strings.TrimSpace(out), "|")
	end, err := ParseLSN(endText)
	if err != nil {
		return nil, err
	}
	t, err := epochTime(clock)
	if err != nil {
		return nil, err
	}
	meta := &LogMeta{Engine: "postgres", Chain: chain, Start: start, End: start, StartText: FormatLSN(start), EndText: FormatLSN(start), EndTime: t}
	if end <= start {
		log("nothing new in the change log since %s", meta.StartText)
		return meta, nil
	}
	args := append(pgConnArgs(s), "--no-password", "-S", s.PITR.Slot, "-E", FormatLSN(end), "--no-loop", "-n")
	log("copying the change log from %s to %s", FormatLSN(start), FormatLSN(end))
	if s.Container != "" {
		files, err := streamTar(ctx, b, WALStreams, toolCmd(ctx, s, pgEnv(s), "sh", append([]string{"-c", receiveScript, "sh"}, args...)...), walFileRe)
		if err != nil {
			return nil, err
		}
		meta.Files = files
	} else {
		dir, err := os.MkdirTemp("", "bp-wal-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		if _, err := runOutput(toolCmd(ctx, s, pgEnv(s), "pg_receivewal", append(args, "-D", dir)...)); err != nil {
			return nil, err
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if !e.Type().IsRegular() || !walFileRe.MatchString(e.Name()) {
				continue
			}
			f, err := os.Open(filepath.Join(dir, e.Name()))
			if err != nil {
				return nil, err
			}
			_, err = b.AddStream(ctx, WALStreams+e.Name(), f)
			f.Close()
			if err != nil {
				return nil, err
			}
			meta.Files = append(meta.Files, e.Name())
		}
	}
	if len(meta.Files) == 0 {
		return nil, errors.New("pg_receivewal copied no change-log files")
	}
	meta.End, meta.EndText = end, FormatLSN(end)
	return meta, nil
}

// streamTar adds the files of the tar archive cmd prints as streams under
// prefix, and fails if cmd fails. Only names matching keep are taken.
func streamTar(ctx context.Context, b *engine.Builder, prefix string, cmd *exec.Cmd, keep *regexp.Regexp) ([]string, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 16 << 10}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	var files []string
	tr := tar.NewReader(stdout)
	var rerr error
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			rerr = err
			break
		}
		name := strings.TrimPrefix(filepath.ToSlash(h.Name), "./")
		if h.Typeflag != tar.TypeReg || !keep.MatchString(name) {
			continue
		}
		if _, err := b.AddStream(ctx, prefix+name, tr); err != nil {
			rerr = err
			break
		}
		files = append(files, name)
	}
	_, _ = io.Copy(io.Discard, stdout)
	werr := cmd.Wait()
	if werr != nil {
		return nil, fmt.Errorf("%s failed: %v: %s", cmd.Args[0], werr, failureText(werr, stderr.String()))
	}
	if rerr != nil {
		return nil, rerr
	}
	sort.Strings(files)
	return files, nil
}

// CaptureLogs copies the change log since start (MySQL) or since the
// replication slot's position (PostgreSQL) into b. It returns where the copy
// sits in the change log; Files is empty when nothing changed.
func CaptureLogs(ctx context.Context, s Spec, b *engine.Builder, start *LogStart, log engine.Logger) (*LogMeta, map[string]any, error) {
	if s.PITR == nil {
		return nil, nil, errors.New("point-in-time recovery is off for this item")
	}
	if err := resolveCredentials(ctx, &s); err != nil {
		return nil, nil, err
	}
	extra := map[string]any{"database": s.Database, "countsExact": false}
	var meta *LogMeta
	var err error
	switch s.Kind {
	case "postgres":
		meta, err = capturePostgres(ctx, s, b, log)
		if err == nil {
			if counts, cerr := pgTableCounts(ctx, s); cerr == nil {
				extra["tables"] = counts
			}
		}
	case "mysql":
		meta, err = captureMySQL(ctx, s, b, start, log)
		if err == nil {
			if counts, cerr := mysqlTableCounts(ctx, s); cerr == nil {
				extra["tables"] = counts
			}
		}
	default:
		return nil, nil, fmt.Errorf("point-in-time recovery isn't available for %s items", s.Kind)
	}
	if err != nil {
		return nil, nil, err
	}
	return meta, extra, nil
}

func pgTableCounts(ctx context.Context, s Spec) (map[string]int64, error) {
	out, err := pgQuery(ctx, s, `SELECT quote_ident(schemaname)||'.'||quote_ident(relname)||'='||n_live_tup FROM pg_stat_user_tables`)
	if err != nil {
		return nil, err
	}
	return parseCounts(strings.Split(strings.TrimSpace(out), "\n")), nil
}

func mysqlTableCounts(ctx context.Context, s Spec) (map[string]int64, error) {
	out, err := mysqlQuery(ctx, s, fmt.Sprintf("SELECT CONCAT(table_name,'=',IFNULL(table_rows,0)) FROM information_schema.tables WHERE table_schema='%s' AND table_type='BASE TABLE'",
		strings.ReplaceAll(s.Database, "'", "''")))
	if err != nil {
		return nil, err
	}
	return parseCounts(strings.Split(strings.TrimSpace(out), "\n")), nil
}
