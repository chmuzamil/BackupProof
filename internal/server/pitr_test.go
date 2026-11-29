package server

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

func at(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

func base(id int64, start, end int64, min int) pitrPoint {
	return pitrPoint{ID: id, Kind: "base", SnapshotID: "b" + string(rune('0'+id)), Engine: "mysql", Chain: "binlog", Start: start, End: end, EndTime: at(min)}
}

func logp(id int64, start, end int64, min int) pitrPoint {
	return pitrPoint{ID: id, Kind: "log", SnapshotID: "l" + string(rune('0'+id)), Engine: "mysql", Chain: "binlog", Start: start, End: end, EndTime: at(min)}
}

func TestPITRSpans(t *testing.T) {
	points := []pitrPoint{
		base(1, 100, 100, 0),
		logp(2, 100, 200, 15),
		{ID: 3, Kind: "log", Engine: "mysql", Chain: "binlog", Start: 200, End: 200, EndTime: at(30)}, // nothing changed: moves the window on, nothing to replay
		logp(4, 200, 300, 45),
	}
	spans := pitrSpans(points)
	if len(spans) != 1 || !spans[0].From.Equal(at(0)) || !spans[0].To.Equal(at(45)) || len(spans[0].Logs) != 2 || spans[0].Gap != nil {
		t.Fatalf("contiguous: %+v", spans)
	}
	// A copy that starts after where the last one ended leaves a gap.
	gapped := append(points, logp(5, 400, 500, 60))
	spans = pitrSpans(gapped)
	if !spans[0].To.Equal(at(45)) || spans[0].Gap == nil || spans[0].Gap.ID != 5 {
		t.Fatalf("gap: %+v", spans[0])
	}
	if msg := pitrGap(spans, gapped); msg == "" {
		t.Error("no gap reported")
	}
	// A new backup after the gap starts a new window, and the gap is closed.
	healed := append(gapped, base(6, 500, 500, 61), logp(7, 500, 600, 75))
	spans = pitrSpans(healed)
	if len(spans) != 2 || !spans[1].To.Equal(at(75)) {
		t.Fatalf("after a new backup: %+v", spans)
	}
	if msg := pitrGap(spans, healed); msg != "" {
		t.Errorf("gap still reported: %s", msg)
	}
	ws := pitrWindows(spans)
	if len(ws) != 2 || !ws[0].To.Equal(at(45)) || !ws[1].From.Equal(at(61)) {
		t.Errorf("windows: %+v", ws)
	}
	// A different change log (the database was reset) doesn't extend a window.
	other := []pitrPoint{base(1, 100, 100, 0), {ID: 2, Kind: "log", SnapshotID: "x", Engine: "mysql", Chain: "mariadb-bin", Start: 4, End: 900, EndTime: at(15)}}
	spans = pitrSpans(other)
	if !spans[0].To.Equal(at(0)) || pitrGap(spans, other) == "" {
		t.Errorf("another chain: %+v", spans[0])
	}
}

func TestPITRPostgresBaseInsideACopy(t *testing.T) {
	// PostgreSQL: the backup's change log is in the backup, and the next copy
	// starts at the replication slot's position, before the backup's end.
	points := []pitrPoint{
		{ID: 1, Kind: "base", SnapshotID: "b", Engine: "postgres", Chain: "73:1", Start: 1000, End: 1100, EndTime: at(0)},
		{ID: 2, Kind: "log", SnapshotID: "l", Engine: "postgres", Chain: "73:1", Start: 900, End: 2000, EndTime: at(15)},
	}
	spans := pitrSpans(points)
	if !spans[0].To.Equal(at(15)) || len(spans[0].Logs) != 1 {
		t.Fatalf("%+v", spans[0])
	}
}

func TestPITRChoose(t *testing.T) {
	points := []pitrPoint{
		base(1, 100, 100, 0), logp(2, 100, 200, 15), logp(3, 200, 300, 30),
		base(4, 300, 300, 31), logp(5, 300, 400, 45), logp(6, 400, 500, 60),
	}
	spans := pitrSpans(points)
	sp, logs, err := pitrChoose(spans, at(20))
	if err != nil || sp.Base.ID != 1 || len(logs) != 2 || logs[1].ID != 3 {
		t.Fatalf("20 min: %+v %+v %v", sp, logs, err)
	}
	// The newest backup that covers the moment, and only the copies up to it.
	sp, logs, err = pitrChoose(spans, at(40))
	if err != nil || sp.Base.ID != 4 || len(logs) != 1 || logs[0].ID != 5 {
		t.Fatalf("40 min: %+v %+v %v", sp, logs, err)
	}
	if _, _, err := pitrChoose(spans, at(61)); err == nil {
		t.Error("a moment after the newest copy")
	}
	if _, _, err := pitrChoose(spans, at(-1)); err == nil {
		t.Error("a moment before the oldest backup")
	}
}

func TestPITRKeep(t *testing.T) {
	now := at(0).Add(10 * 24 * time.Hour)
	day := 24 * 60
	points := []pitrPoint{
		base(1, 100, 100, 0), logp(2, 100, 200, day),
		base(3, 200, 200, 2*day), logp(4, 200, 300, 3*day),
		base(5, 300, 300, 5*day), logp(6, 300, 400, 6*day),
	}
	keep, forget := pitrKeep(points, 7, now)
	// Seven days back is day 3: the backup from day 2 is where that starts.
	if len(keep) != 2 || keep[0].ID != 3 || keep[1].ID != 5 {
		t.Fatalf("keep: %+v", keep)
	}
	if len(forget) != 1 || forget[0].ID != 2 {
		t.Fatalf("forget: %+v", forget)
	}
}

func TestPITRStart(t *testing.T) {
	if pitrStart(nil) != nil {
		t.Error("a start without a backup")
	}
	st := pitrStart([]pitrPoint{base(1, 100, 100, 0), logp(2, 100, 200, 15)})
	if st == nil || st.Pos != 200 {
		t.Errorf("after a copy: %+v", st)
	}
	// A backup newer than the last copy (after a gap) starts at the backup.
	st = pitrStart([]pitrPoint{base(1, 100, 100, 0), logp(2, 100, 200, 15), base(3, 500, 500, 20)})
	if st == nil || st.Pos != 500 {
		t.Errorf("after a newer backup: %+v", st)
	}
}

func TestAgentAtLeast(t *testing.T) {
	for v, want := range map[string]bool{"backupproof/1.2.0": true, "backupproof/1.1.0": false, "backupproof/2.0.1": true, "backupproof/0.9.0": false, "dev": true} {
		if agentAtLeast(v, 1, 2) != want {
			t.Errorf("%s", v)
		}
	}
}
