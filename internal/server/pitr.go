package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/protocol"
	"github.com/chmuzamil/backupproof/internal/source"
)

// Point-in-time recovery on the dashboard. Every backup of an item with it
// on records where it sits in the database's change log, and a "logs" job
// copies the change log every few minutes. Each is a signed proof, and
// pitr_points keeps their positions. A backup plus the copies that follow on
// from it without a gap can be put back to any moment between the backup and
// the newest copy: that's the item's recovery window.

const pitrSchema = `
CREATE TABLE IF NOT EXISTS pitr_points (
  id INTEGER PRIMARY KEY, source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK (kind IN ('base','log')), snapshot_id TEXT NOT NULL, root TEXT NOT NULL,
  engine TEXT NOT NULL, chain TEXT NOT NULL, start_pos INTEGER NOT NULL, end_pos INTEGER NOT NULL,
  start_text TEXT NOT NULL, end_text TEXT NOT NULL, end_time TEXT NOT NULL, created TEXT NOT NULL,
  forgotten INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS pitr_points_source ON pitr_points(source_id, id);
`

// logsKind is the job that copies an item's change log.
const logsKind = "logs"

// pitrSlot is the PostgreSQL replication slot for an item.
func pitrSlot(sourceID int64) string { return fmt.Sprintf("backupproof_%d", sourceID) }

type pitrPoint struct {
	ID         int64
	Kind       string // base | log
	SnapshotID string // "" for a log copy in which nothing changed
	Root       string
	Engine     string
	Chain      string
	Start, End int64
	StartText  string
	EndText    string
	EndTime    time.Time
}

func (s *Store) addPITRPoint(sourceID int64, kind, snapshotID, root string, m *source.LogMeta) error {
	_, err := s.db.Exec(`INSERT INTO pitr_points(source_id,kind,snapshot_id,root,engine,chain,start_pos,end_pos,start_text,end_text,end_time,created)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, sourceID, kind, snapshotID, root, m.Engine, m.Chain, m.Start, m.End, m.StartText, m.EndText,
		m.EndTime.UTC().Format(time.RFC3339Nano), now())
	return err
}

// pitrPoints are an item's backups and change-log copies still in storage.
func (s *Store) pitrPoints(sourceID int64) ([]pitrPoint, error) {
	rows, err := s.db.Query(`SELECT id,kind,snapshot_id,root,engine,chain,start_pos,end_pos,start_text,end_text,end_time
FROM pitr_points WHERE source_id=? AND forgotten=0 ORDER BY id`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pitrPoint
	for rows.Next() {
		var p pitrPoint
		var t string
		if err := rows.Scan(&p.ID, &p.Kind, &p.SnapshotID, &p.Root, &p.Engine, &p.Chain, &p.Start, &p.End, &p.StartText, &p.EndText, &t); err != nil {
			return nil, err
		}
		p.EndTime, _ = time.Parse(time.RFC3339Nano, t)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) forgetPITRPoints(ids []int64) error {
	for _, id := range ids {
		if _, err := s.db.Exec("UPDATE pitr_points SET forgotten=1 WHERE id=?", id); err != nil {
			return err
		}
	}
	return nil
}

// pitrSpan is one backup and the change-log copies that follow on from it.
type pitrSpan struct {
	Base     pitrPoint
	From, To time.Time   // from the backup to the newest copy that follows on
	Logs     []pitrPoint // copies holding change log to replay, oldest first
	// Gap is the first copy that doesn't follow on, if any.
	Gap *pitrPoint
}

// pitrSpans works out what each backup can be put back to.
func pitrSpans(points []pitrPoint) []pitrSpan {
	var logs []pitrPoint
	for _, p := range points {
		if p.Kind == "log" {
			logs = append(logs, p)
		}
	}
	sort.SliceStable(logs, func(i, j int) bool {
		if logs[i].Start != logs[j].Start {
			return logs[i].Start < logs[j].Start
		}
		return logs[i].End < logs[j].End
	})
	var spans []pitrSpan
	for _, b := range points {
		if b.Kind != "base" {
			continue
		}
		sp := pitrSpan{Base: b, From: b.EndTime, To: b.EndTime}
		cur := b.End
		for i := range logs {
			l := logs[i]
			if l.Engine != b.Engine || l.Chain != b.Chain || l.End < cur {
				continue
			}
			if l.Start > cur {
				sp.Gap = &logs[i]
				break
			}
			if l.EndTime.After(sp.To) {
				sp.To = l.EndTime
			}
			if l.End > cur {
				cur = l.End
			}
			if l.SnapshotID != "" && l.End > b.End {
				sp.Logs = append(sp.Logs, l)
			}
		}
		spans = append(spans, sp)
	}
	return spans
}

// pitrChoose picks the backup and change-log copies that put the database
// back as it was at t: the newest backup whose window covers t, and its
// copies up to the first that reaches t.
func pitrChoose(spans []pitrSpan, t time.Time) (*pitrSpan, []pitrPoint, error) {
	var best *pitrSpan
	for i := range spans {
		sp := &spans[i]
		if t.Before(sp.From) || t.After(sp.To) {
			continue
		}
		if best == nil || sp.From.After(best.From) {
			best = sp
		}
	}
	if best == nil {
		return nil, nil, errors.New("the database can't be put back to that moment: it's outside the times point-in-time recovery covers")
	}
	var logs []pitrPoint
	for _, l := range best.Logs {
		logs = append(logs, l)
		if !l.EndTime.Before(t) {
			break
		}
	}
	return best, logs, nil
}

// PITRStatus is what an item's page says about point-in-time recovery.
type PITRStatus struct {
	EveryMinutes int `json:"everyMinutes"`
	KeepDays     int `json:"keepDays"`
	// Windows are the stretches of time the database can be put back to,
	// oldest first; the last one normally ends minutes ago.
	Windows []PITRWindow `json:"windows"`
	// Problem says why there's no window, or why the newest one stopped.
	Problem string `json:"problem,omitempty"`
}

type PITRWindow struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

func pitrWindows(spans []pitrSpan) []PITRWindow {
	var ws []PITRWindow
	for _, sp := range spans {
		ws = append(ws, PITRWindow{From: sp.From, To: sp.To})
	}
	sort.Slice(ws, func(i, j int) bool { return ws[i].From.Before(ws[j].From) })
	var out []PITRWindow
	for _, w := range ws {
		if n := len(out); n > 0 && !w.From.After(out[n-1].To) {
			if w.To.After(out[n-1].To) {
				out[n-1].To = w.To
			}
			continue
		}
		out = append(out, w)
	}
	return out
}

func (s *Server) pitrStatus(src *Source) *PITRStatus {
	p := src.Spec.PITR
	if p == nil {
		return nil
	}
	st := &PITRStatus{EveryMinutes: p.EveryMinutes, KeepDays: p.KeepDays, Windows: []PITRWindow{}}
	points, err := s.store.pitrPoints(src.ID)
	if err != nil {
		st.Problem = err.Error()
		return st
	}
	spans := pitrSpans(points)
	if len(spans) == 0 {
		st.Problem = "Starts with the next backup."
		return st
	}
	st.Windows = pitrWindows(spans)
	if gap := pitrGap(spans, points); gap != "" {
		st.Problem = gap
	}
	return st
}

// pitrGap says why the newest backup's window stops short of the newest
// change-log copy, or "" if it doesn't.
func pitrGap(spans []pitrSpan, points []pitrPoint) string {
	newest := spans[len(spans)-1]
	var last *pitrPoint
	for i := range points {
		if points[i].Kind == "log" && points[i].EndTime.After(newest.Base.EndTime) {
			last = &points[i]
		}
	}
	if last == nil || !last.EndTime.After(newest.To) {
		return ""
	}
	at := newest.To.UTC().Format("2 Jan 15:04 MST")
	if newest.Gap != nil && newest.Gap.Chain == newest.Base.Chain {
		return fmt.Sprintf("Part of the change log after %s is missing (the next copy starts at %s), so later moments can't be restored until the next backup.", at, newest.Gap.StartText)
	}
	return fmt.Sprintf("The database's change log started again after %s (the database was reset, restored or failed over), so later moments can't be restored until the next backup.", at)
}

// pitrKeep works out, for an item, which backups point-in-time recovery
// still starts from, and which change-log copies it no longer needs.
func pitrKeep(points []pitrPoint, keepDays int, now time.Time) (keepBases []pitrPoint, forget []pitrPoint) {
	cutoff := now.Add(-time.Duration(keepDays) * 24 * time.Hour)
	spans := pitrSpans(points)
	var anchor *pitrSpan
	for i := range spans {
		if !spans[i].From.After(cutoff) && (anchor == nil || spans[i].From.After(anchor.From)) {
			anchor = &spans[i]
		}
	}
	needed := map[int64]bool{}
	for _, sp := range spans {
		if anchor != nil && sp.From.Before(anchor.From) {
			continue
		}
		keepBases = append(keepBases, sp.Base)
		for _, l := range sp.Logs {
			needed[l.ID] = true
		}
	}
	for _, p := range points {
		if p.Kind == "log" && !needed[p.ID] && p.EndTime.Before(cutoff) {
			forget = append(forget, p)
		}
	}
	return keepBases, forget
}

// pitrJobParams is what a "logs" job was asked to do.
type pitrJobParams struct {
	Stop   bool    `json:"stop,omitempty"`
	Forget []int64 `json:"forget,omitempty"` // points removed once the job succeeds
}

// logsLease fills in a change-log job: where the copy starts, and the old
// copies to remove on the way.
func (s *Server) logsLease(job *Job, src *Source, lease *protocol.Lease) error {
	var p pitrJobParams
	if raw, err := s.store.JobParams(job.ID); err == nil && len(raw) > 0 && string(raw) != "null" {
		_ = json.Unmarshal(raw, &p)
	}
	if p.Stop {
		lease.Source.PITR = &source.PITR{Slot: pitrSlot(src.ID)}
		lease.PITR = &protocol.PITRLease{Stop: true}
		return nil
	}
	if src.Spec.PITR == nil {
		return errors.New("point-in-time recovery is off for this item")
	}
	points, err := s.store.pitrPoints(src.ID)
	if err != nil {
		return err
	}
	lease.PITR = &protocol.PITRLease{Start: pitrStart(points)}
	if lease.PITR.Start == nil {
		return errors.New("the change log is copied once a backup has recorded where it starts")
	}
	_, forget := pitrKeep(points, src.Spec.PITR.KeepDays, time.Now())
	for _, f := range forget {
		if f.SnapshotID != "" {
			lease.PITR.Forget = append(lease.PITR.Forget, f.SnapshotID)
		}
		p.Forget = append(p.Forget, f.ID)
	}
	return s.store.SetJobParams(job.ID, p)
}

// pitrStart is where the next copy of the change log begins: the end of the
// newest copy, or the newest backup's position if that's later (a copy that
// starts there is enough for that backup, and it skips a gap).
func pitrStart(points []pitrPoint) *source.LogStart {
	var base, last *pitrPoint
	for i := range points {
		p := &points[i]
		if p.Kind == "base" {
			base = p
		} else if last == nil || p.End > last.End {
			last = p
		}
	}
	if base == nil {
		return nil
	}
	if last != nil && last.Chain == base.Chain && last.End >= base.End {
		return &source.LogStart{Chain: last.Chain, Pos: last.End}
	}
	return &source.LogStart{Chain: base.Chain, Pos: base.End}
}

// pitrProtect lists the backups retention must keep for an item.
func (s *Server) pitrProtect(src *Source) []string {
	if src.Spec.PITR == nil {
		return nil
	}
	points, err := s.store.pitrPoints(src.ID)
	if err != nil {
		return nil
	}
	keep, _ := pitrKeep(points, src.Spec.PITR.KeepDays, time.Now())
	var out []string
	for _, b := range keep {
		out = append(out, b.SnapshotID)
	}
	return out
}

// pitrDrillLogs adds the change-log copies after the backup under test, so
// a restore test proves they replay.
func (s *Server) pitrDrillLogs(src *Source, lease *protocol.Lease) {
	if src.Spec.PITR == nil || lease.SnapshotID == "" {
		return
	}
	points, err := s.store.pitrPoints(src.ID)
	if err != nil {
		return
	}
	for _, sp := range pitrSpans(points) {
		if sp.Base.SnapshotID == lease.SnapshotID && len(sp.Logs) > 0 {
			if lease.PITR == nil {
				lease.PITR = &protocol.PITRLease{}
			}
			lease.PITR.Logs = logRefs(sp.Logs)
			return
		}
	}
}

func logRefs(points []pitrPoint) []source.LogRef {
	out := make([]source.LogRef, len(points))
	for i, p := range points {
		out[i] = source.LogRef{SnapshotID: p.SnapshotID, Root: p.Root}
	}
	return out
}

// pitrRestoreLease picks the backup and change-log copies for a restore to a moment.
func (s *Server) pitrRestoreLease(src *Source, p *protocol.Restore, lease *protocol.Lease) error {
	t, err := time.Parse(time.RFC3339, p.PointInTime)
	if err != nil {
		return fmt.Errorf("the moment to restore to: %w", err)
	}
	points, err := s.store.pitrPoints(src.ID)
	if err != nil {
		return err
	}
	sp, logs, err := pitrChoose(pitrSpans(points), t)
	if err != nil {
		return err
	}
	root, err := s.attestedRoot(src.ID, sp.Base.SnapshotID)
	if err != nil {
		return err
	}
	p.SnapshotID = sp.Base.SnapshotID
	lease.SnapshotID, lease.ExpectedRoot = sp.Base.SnapshotID, root
	lease.PITR = &protocol.PITRLease{Logs: logRefs(logs), Target: t.UTC()}
	return nil
}

// checkPointInTime checks a restore to a moment can be done, and names the
// backup it starts from.
func (s *Server) checkPointInTime(src *Source, req *protocol.Restore) error {
	if src.Spec.PITR == nil && !s.store.hasPITRPoints(src.ID) {
		return errors.New("point-in-time recovery isn't on for this item")
	}
	t, err := time.Parse(time.RFC3339, req.PointInTime)
	if err != nil {
		return errors.New("give the moment to restore to as a date and time")
	}
	if t.After(time.Now().Add(5 * time.Minute)) {
		return errors.New("that moment is in the future")
	}
	points, err := s.store.pitrPoints(src.ID)
	if err != nil {
		return err
	}
	sp, _, err := pitrChoose(pitrSpans(points), t)
	if err != nil {
		return err
	}
	req.PointInTime = t.UTC().Format(time.RFC3339Nano)
	req.SnapshotID = sp.Base.SnapshotID
	return nil
}

func (s *Store) hasPITRPoints(sourceID int64) bool {
	var n int
	return s.db.QueryRow("SELECT count(*) FROM pitr_points WHERE source_id=? AND forgotten=0", sourceID).Scan(&n) == nil && n > 0
}

// recordPITRProof notes where a signed backup or change-log copy sits in the
// change log, from the statement the agent signed.
func (s *Server) recordPITRProof(job *Job, src *Source, snap string, st *proof.Statement) {
	var pred struct {
		SourceMeta map[string]any `json:"sourceMeta"`
		ChangeLog  bool           `json:"changeLog"`
	}
	if json.Unmarshal(st.Predicate, &pred) != nil {
		return
	}
	m := source.LogMetaOf(pred.SourceMeta)
	if m == nil || len(st.Subject) == 0 {
		return
	}
	kind := "base"
	if job.Kind == logsKind {
		if !pred.ChangeLog {
			return
		}
		kind = "log"
	}
	if err := s.store.addPITRPoint(src.ID, kind, snap, st.Subject[0].Digest["blake3"], m); err != nil {
		s.log.Printf("%s: could not record the change-log position: %v", src.Name, err)
	}
}

// logsJobDone records a finished change-log copy: a copy in which nothing
// changed only moves the window on, and old copies it removed are noted.
func (s *Server) logsJobDone(job *Job, ok bool, result any) {
	var p pitrJobParams
	if raw, err := s.store.JobParams(job.ID); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &p)
	}
	src, err := s.store.Source(job.SourceID)
	if err != nil || p.Stop {
		return
	}
	if !ok {
		return
	}
	if err := s.store.forgetPITRPoints(p.Forget); err != nil {
		s.log.Printf("%s: could not record removed change-log copies: %v", src.Name, err)
	}
	b, _ := json.Marshal(result)
	var res struct {
		SnapshotID string          `json:"snapshotId"`
		PITR       *source.LogMeta `json:"pitr"`
	}
	if json.Unmarshal(b, &res) == nil && res.SnapshotID == "" && res.PITR != nil && res.PITR.Engine != "" {
		if err := s.store.addPITRPoint(src.ID, "log", "", "", res.PITR); err != nil {
			s.log.Printf("%s: could not record the change-log position: %v", src.Name, err)
		}
	}
	s.checkPITRGap(src)
}

// checkPITRGap raises or closes the alert for a broken change log.
func (s *Server) checkPITRGap(src *Source) {
	sid := src.ID
	if src.Spec.PITR == nil {
		s.resolve("pitr-gap", &sid, nil)
		return
	}
	points, err := s.store.pitrPoints(src.ID)
	if err != nil {
		return
	}
	spans := pitrSpans(points)
	if len(spans) == 0 {
		return
	}
	if gap := pitrGap(spans, points); gap != "" {
		s.alert("pitr-gap", &sid, nil, src.Name+": "+gap+" Run a backup now to start again from there.")
	} else {
		s.resolve("pitr-gap", &sid, nil)
	}
}

// schedulePITR copies each item's change log every few minutes, once a
// backup has recorded where it starts.
func (s *Server) schedulePITR(now time.Time, sources []Source) {
	for i := range sources {
		src := &sources[i]
		p := src.Spec.PITR
		if !src.Enabled || p == nil {
			continue
		}
		var bases int
		var last sql.NullString
		if err := s.store.db.QueryRow("SELECT count(*) FROM pitr_points WHERE source_id=? AND kind='base' AND forgotten=0", src.ID).Scan(&bases); err != nil || bases == 0 {
			continue
		}
		if err := s.store.db.QueryRow("SELECT max(created) FROM jobs WHERE source_id=? AND kind=?", src.ID, logsKind).Scan(&last); err != nil {
			continue
		}
		if last.Valid {
			if t, err := time.Parse(time.RFC3339Nano, last.String); err == nil && now.Sub(t) < time.Duration(p.EveryMinutes)*time.Minute {
				continue
			}
		}
		if _, err := s.store.EnqueueJob(logsKind, src.ID, src.AgentID, "change-log"); err == nil {
			s.wake(src.AgentID)
		}
	}
	// Finished copies pile up quickly; their outcome lives on in the proofs
	// and the recovery window.
	if now.Minute() == 0 && now.Second() < 20 {
		cut := now.Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano)
		if _, err := s.store.db.Exec("DELETE FROM jobs WHERE kind=? AND state='succeeded' AND finished < ?", logsKind, cut); err != nil {
			s.log.Printf("scheduler: removing old change-log jobs: %v", err)
		}
	}
}

// pitrChanged is called when an item is saved: turning point-in-time
// recovery off for PostgreSQL removes its replication slot, so the database
// server stops keeping change log for it.
func (s *Server) pitrChanged(existing *Source, saved *Source) {
	if existing == nil || existing.Spec.PITR == nil || saved.Spec.PITR != nil {
		return
	}
	if _, err := s.store.db.Exec("DELETE FROM jobs WHERE source_id=? AND kind=? AND state='queued'", existing.ID, logsKind); err != nil {
		s.log.Printf("%s: %v", existing.Name, err)
	}
	if existing.Spec.Kind != "postgres" {
		return
	}
	b, _ := json.Marshal(pitrJobParams{Stop: true})
	if _, err := s.store.db.Exec("INSERT INTO jobs(kind,source_id,agent_id,state,trigger,created,params) VALUES(?,?,?,'queued','manual',?,?)",
		logsKind, existing.ID, existing.AgentID, now(), string(b)); err != nil {
		s.log.Printf("%s: could not queue removing the replication slot: %v", existing.Name, err)
		return
	}
	s.wake(existing.AgentID)
}

var agentVersionRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// agentAtLeast reports whether an agent's version is at least major.minor.
// Builds without a release version count as new enough.
func agentAtLeast(version string, major, minor int) bool {
	m := agentVersionRe.FindStringSubmatch(version)
	if m == nil {
		return true
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	return a > major || (a == major && b >= minor)
}
