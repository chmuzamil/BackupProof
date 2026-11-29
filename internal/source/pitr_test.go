package source

import (
	"errors"
	"testing"
)

func TestLSN(t *testing.T) {
	for _, s := range []string{"0/3000060", "16/B374D848", "FFFFFFFF/FFFFFFFF"} {
		v, err := ParseLSN(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := FormatLSN(v); got != s {
			t.Errorf("%s -> %d -> %s", s, v, got)
		}
	}
	a, _ := ParseLSN("0/FFFFFFFF")
	b, _ := ParseLSN("1/0")
	if a >= b {
		t.Error("LSNs don't compare in order")
	}
	if _, err := ParseLSN("nonsense"); err == nil {
		t.Error("parsed nonsense")
	}
}

func TestParseCoordinates(t *testing.T) {
	for _, c := range []struct {
		head, base string
		n, off     int64
	}{
		{"-- MySQL dump\n--\n-- Position to start replication or point-in-time recovery from\n--\n\n-- CHANGE REPLICATION SOURCE TO SOURCE_LOG_FILE='binlog.000012', SOURCE_LOG_POS=157;\n", "binlog", 12, 157},
		{"-- CHANGE MASTER TO MASTER_LOG_FILE='mysql-bin.000003', MASTER_LOG_POS=342;\n", "mysql-bin", 3, 342},
	} {
		base, pos, ok := ParseCoordinates(c.head)
		if !ok || base != c.base || pos>>32 != c.n || BinlogOffset(pos) != c.off {
			t.Errorf("%q: %s %d %v", c.head, base, pos, ok)
		}
		if f := BinlogFile(base, pos); f != c.base+"."+map[int64]string{12: "000012", 3: "000003"}[c.n] {
			t.Errorf("file name %s", f)
		}
	}
	if _, _, ok := ParseCoordinates("-- MySQL dump without coordinates"); ok {
		t.Error("found coordinates in a dump without them")
	}
}

func TestParseBasebackupLog(t *testing.T) {
	out := `pg_basebackup: initiating base backup, waiting for checkpoint to complete
pg_basebackup: checkpoint completed
pg_basebackup: write-ahead log start point: 0/2000028 on timeline 1
pg_basebackup: write-ahead log end point: 0/2000100
pg_basebackup: syncing data to disk ...
pg_basebackup: base backup completed`
	start, end, err := ParseBasebackupLog(out)
	if err != nil || FormatLSN(start) != "0/2000028" || FormatLSN(end) != "0/2000100" {
		t.Fatalf("%v %v %v", FormatLSN(start), FormatLSN(end), err)
	}
	if _, _, err := ParseBasebackupLog("pg_basebackup: base backup completed"); err == nil {
		t.Error("no positions, no error")
	}
}

func TestBinlogsToCopy(t *testing.T) {
	files, base, err := ParseBinaryLogs("binlog.000010\t1200\tNo\nbinlog.000011\t900\tNo\nbinlog.000012\t157\tNo\n")
	if err != nil || base != "binlog" || len(files) != 3 {
		t.Fatal(files, base, err)
	}
	names := func(fs []binlogFile) (out []string) {
		for _, f := range fs {
			out = append(out, f.Name)
		}
		return out
	}
	// From the middle of 10: 10 and 11 are closed; 12 is the current file.
	got, err := BinlogsToCopy(files, base, LogStart{Chain: "binlog", Pos: BinlogPos(10, 500)})
	if err != nil || len(got) != 2 || got[0].Name != "binlog.000010" || got[1].Name != "binlog.000011" {
		t.Errorf("from 10:500: %v %v", names(got), err)
	}
	// 10 was copied to its end last time.
	got, _ = BinlogsToCopy(files, base, LogStart{Chain: "binlog", Pos: BinlogPos(10, 1200)})
	if len(got) != 1 || got[0].Name != "binlog.000011" {
		t.Errorf("from the end of 10: %v", names(got))
	}
	// The file the copy starts in is gone.
	if _, err := BinlogsToCopy(files, base, LogStart{Chain: "binlog", Pos: BinlogPos(9, 4)}); !errors.Is(err, ErrLogGap) {
		t.Errorf("a purged file: %v", err)
	}
	// The binary log was renamed.
	if _, err := BinlogsToCopy(files, base, LogStart{Chain: "mysql-bin", Pos: BinlogPos(10, 4)}); !errors.Is(err, ErrLogGap) {
		t.Errorf("a renamed log: %v", err)
	}
	if _, _, err := ParseBinaryLogs(""); err == nil {
		t.Error("no binary logs, no error")
	}
}

func TestPITRValidate(t *testing.T) {
	ok := Spec{Name: "db", Kind: "mysql", Database: "shop", PITR: &PITR{EveryMinutes: 15, KeepDays: 7}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]Spec{
		"files":   {Name: "x", Kind: "files", Paths: []string{"/srv"}, PITR: &PITR{EveryMinutes: 15, KeepDays: 7}},
		"every":   {Name: "x", Kind: "postgres", Database: "d", PITR: &PITR{EveryMinutes: 2, KeepDays: 7}},
		"keep":    {Name: "x", Kind: "postgres", Database: "d", PITR: &PITR{EveryMinutes: 5, KeepDays: 90}},
		"slot":    {Name: "x", Kind: "postgres", Database: "d", PITR: &PITR{EveryMinutes: 5, KeepDays: 7, Slot: "x'; DROP"}},
		"mongodb": {Name: "x", Kind: "mongodb", Host: "h", PITR: &PITR{EveryMinutes: 5, KeepDays: 7}},
	} {
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLogMetaOf(t *testing.T) {
	m := map[string]any{"pitr": map[string]any{"engine": "postgres", "chain": "7301:1", "start": float64(100), "end": float64(200), "endTime": "2026-11-30T10:00:00Z"}}
	lm := LogMetaOf(m)
	if lm == nil || lm.Engine != "postgres" || lm.End != 200 || lm.EndTime.IsZero() {
		t.Fatalf("%+v", lm)
	}
	if LogMetaOf(map[string]any{}) != nil {
		t.Error("meta without a position")
	}
}

func TestHeaderOnly(t *testing.T) {
	empty := "binlog.000013\t4\tFormat_desc\t1\t126\tServer ver: 8.4.3, Binlog ver: 4\nbinlog.000013\t126\tPrevious_gtids\t1\t157\t\n"
	if !HeaderOnly(empty) {
		t.Error("a new file counted as changed")
	}
	maria := "mysql-bin.000004\t4\tFormat_desc\t1\t256\tServer ver: 11.4.4-MariaDB\nmysql-bin.000004\t256\tGtid_list\t1\t299\t[0-1-12]\nmysql-bin.000004\t299\tBinlog_checkpoint\t1\t342\tmysql-bin.000003\n"
	if !HeaderOnly(maria) {
		t.Error("a new MariaDB file counted as changed")
	}
	if HeaderOnly(empty + "binlog.000013\t157\tAnonymous_Gtid\t1\t236\tSET @@SESSION.GTID_NEXT= 'ANONYMOUS'\n") {
		t.Error("a file with a change counted as empty")
	}
}
