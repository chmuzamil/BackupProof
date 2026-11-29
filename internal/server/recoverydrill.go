package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/protocol"
	"github.com/chmuzamil/backupproof/internal/source"
)

// A recovery drill acts out losing a server: everything that server backs up
// is restore-tested on another server, from storage alone, one item after
// another in the recovery plan's order, and the whole run is timed. Agents run
// each item as an ordinary restore test, so they need no upgrade. Each item's
// proof is signed by the server that ran it; the drill's record lists those
// proofs and is itself written to the ledger.
//
// It says nothing about an item's own status: an item's restore tests run
// where its settings say, and a drill is a separate rehearsal.

const (
	recoveryDrillKind = "recovery-drill"
	// A drill that hasn't finished in this time is closed as failed, so a
	// test server that went away can't leave it open for ever.
	recoveryDrillTimeout = 48 * time.Hour
)

var recoveryDrillEvery = map[int]bool{0: true, 30: true, 90: true}

type recoveryDrillParams struct {
	DrillID    int64  `json:"drillId"`
	SnapshotID string `json:"snapshotId"`
	Root       string `json:"root"`
}

// RecoveryDrillItem is one item of the lost server.
type RecoveryDrillItem struct {
	SourceID   int64  `json:"sourceId"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	JobID      int64  `json:"jobId,omitempty"`
	SnapshotID string `json:"snapshotId,omitempty"`
	// State: queued, running, passed, failed.
	State   string `json:"state"`
	Level   string `json:"level,omitempty"`
	ProofID int64  `json:"proofId,omitempty"`
	RTOMs   *int64 `json:"rtoMs,omitempty"`
	Error   string `json:"error,omitempty"`
	// Note says what this rehearsal couldn't cover.
	Note string `json:"note,omitempty"`
}

type RecoveryDrill struct {
	ID         int64               `json:"id"`
	AgentID    int64               `json:"agentId"`
	AgentName  string              `json:"agentName"`
	TesterID   int64               `json:"testerId"`
	TesterName string              `json:"testerName"`
	Trigger    string              `json:"trigger"`
	Created    string              `json:"created"`
	Finished   string              `json:"finished,omitempty"`
	Passed     *bool               `json:"passed,omitempty"`
	TotalMs    int64               `json:"totalMs,omitempty"`
	Items      []RecoveryDrillItem `json:"items"`
	LedgerSeq  int64               `json:"ledgerSeq,omitempty"`
}

// RecoveryDrillPlan is when a server's recovery drill runs by itself.
type RecoveryDrillPlan struct {
	TesterID  int64 `json:"testerId"`
	EveryDays int   `json:"everyDays"` // 0: only when started by a person
}

// --- store -------------------------------------------------------------------

const recoveryDrillCols = "id,agent_id,tester_id,trigger,created,IFNULL(finished,''),passed,IFNULL(total_ms,0),items,IFNULL(ledger_seq,0)"

func scanRecoveryDrill(row interface{ Scan(...any) error }) (*RecoveryDrill, error) {
	var d RecoveryDrill
	var passed sql.NullBool
	var items string
	if err := row.Scan(&d.ID, &d.AgentID, &d.TesterID, &d.Trigger, &d.Created, &d.Finished, &passed, &d.TotalMs, &items, &d.LedgerSeq); err != nil {
		return nil, err
	}
	if passed.Valid {
		d.Passed = &passed.Bool
	}
	if err := json.Unmarshal([]byte(items), &d.Items); err != nil {
		return nil, fmt.Errorf("recovery drill #%d: %w", d.ID, err)
	}
	return &d, nil
}

func (s *Store) RecoveryDrill(id int64) (*RecoveryDrill, error) {
	return scanRecoveryDrill(s.db.QueryRow("SELECT "+recoveryDrillCols+" FROM recovery_drills WHERE id=?", id))
}

// RecoveryDrills lists drills, newest first: one server's (agentID > 0), or
// those still running (agentID == -1), or all.
func (s *Store) RecoveryDrills(agentID int64, limit int) ([]RecoveryDrill, error) {
	q := "SELECT " + recoveryDrillCols + " FROM recovery_drills"
	var args []any
	switch {
	case agentID > 0:
		q += " WHERE agent_id=?"
		args = append(args, agentID)
	case agentID == -1:
		q += " WHERE finished IS NULL"
	}
	rows, err := s.db.Query(q+" ORDER BY id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RecoveryDrill{}
	for rows.Next() {
		d, err := scanRecoveryDrill(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *Store) saveRecoveryDrill(d *RecoveryDrill) error {
	items, err := json.Marshal(d.Items)
	if err != nil {
		return err
	}
	var passed any
	if d.Passed != nil {
		passed = *d.Passed
	}
	var finished any
	if d.Finished != "" {
		finished = d.Finished
	}
	if d.ID == 0 {
		res, err := s.db.Exec("INSERT INTO recovery_drills(agent_id,tester_id,trigger,created,items) VALUES(?,?,?,?,?)",
			d.AgentID, d.TesterID, d.Trigger, d.Created, string(items))
		if err != nil {
			return err
		}
		d.ID, err = res.LastInsertId()
		return err
	}
	_, err = s.db.Exec("UPDATE recovery_drills SET items=?, finished=?, passed=?, total_ms=?, ledger_seq=? WHERE id=?",
		string(items), finished, passed, d.TotalMs, d.LedgerSeq, d.ID)
	return err
}

// --- running a drill -----------------------------------------------------------

// rdMu keeps updates of one drill from overwriting each other: items finish
// on their own, from agent requests and the scheduler.
var rdMu sync.Mutex

func recoveryPlanKey(agentID int64) string {
	return "recovery_drill_plan:" + strconv.FormatInt(agentID, 10)
}

func (s *Server) recoveryDrillPlan(agentID int64) RecoveryDrillPlan {
	var p RecoveryDrillPlan
	_ = json.Unmarshal([]byte(s.store.Setting(recoveryPlanKey(agentID))), &p)
	return p
}

// startRecoveryDrill queues a restore test of every item of agentID on testerID.
func (s *Server) startRecoveryDrill(agentID, testerID int64, trigger string, at time.Time) (*RecoveryDrill, error) {
	a, err := s.store.Agent(agentID)
	if err != nil || a.Removed {
		return nil, errors.New("server not found")
	}
	if testerID == agentID {
		return nil, errors.New("choose another server to run the drill on: it acts out this one being lost")
	}
	t, err := s.store.Agent(testerID)
	if err != nil || t.Removed || t.Revoked {
		return nil, errors.New("choose a connected server to run the drill on")
	}
	running, err := s.store.RecoveryDrills(-1, 100)
	if err != nil {
		return nil, err
	}
	for _, d := range running {
		if d.AgentID == agentID {
			return nil, errors.New("a recovery drill of this server is already running")
		}
	}
	sources, err := s.store.Sources()
	if err != nil {
		return nil, err
	}
	var mine []Source
	for _, src := range sources {
		if src.AgentID == agentID {
			mine = append(mine, src)
		}
	}
	if len(mine) == 0 {
		return nil, errors.New("this server doesn't back anything up yet")
	}
	sort.SliceStable(mine, func(i, j int) bool {
		x, _ := planStage(mine[i].Spec.Kind)
		y, _ := planStage(mine[j].Spec.Kind)
		if x != y {
			return x < y
		}
		return mine[i].Name < mine[j].Name
	})
	d := &RecoveryDrill{AgentID: agentID, TesterID: testerID, Trigger: trigger, Created: at.UTC().Format(time.RFC3339Nano)}
	roots := map[int64]string{}
	for _, src := range mine {
		it := RecoveryDrillItem{SourceID: src.ID, Name: src.Name, Kind: src.Spec.Kind, State: "queued"}
		if id, root, err := s.attestedSnapshot(src.ID); err != nil {
			it.State, it.Error = "failed", "It has never been backed up, so it couldn't come back."
		} else {
			it.SnapshotID, roots[src.ID] = id, root
		}
		if note := recoveryAppNote(&src); note != "" {
			it.Note = note
		}
		d.Items = append(d.Items, it)
	}
	if err := s.store.saveRecoveryDrill(d); err != nil {
		return nil, err
	}
	for i := range d.Items {
		it := &d.Items[i]
		if it.State != "queued" {
			continue
		}
		jid, err := s.store.EnqueueJobParams(recoveryDrillKind, it.SourceID, testerID, trigger, recoveryDrillParams{d.ID, it.SnapshotID, roots[it.SourceID]})
		if err != nil {
			it.State, it.Error = "failed", "Couldn't queue its restore test: "+err.Error()
			continue
		}
		it.JobID = jid
	}
	rdMu.Lock()
	err = s.store.saveRecoveryDrill(d)
	rdMu.Unlock()
	if err != nil {
		return nil, err
	}
	s.audit("recovery drill", "start", fmt.Sprintf("drill #%d of %q on %q (%s), %d items", d.ID, a.Name, t.Name, trigger, len(d.Items)))
	s.wake(testerID)
	s.refreshRecoveryDrill(d.ID, at)
	return s.store.RecoveryDrill(d.ID)
}

// recoveryAppNote says when an item's app test can't run away from its own
// server: it reads a setting from a container there.
func recoveryAppNote(src *Source) string {
	at := src.Spec.Drill.AppTest
	if at == nil {
		return ""
	}
	env := at.App.Env
	if at.Database != nil {
		env = append(append([]source.AppEnv(nil), env...), at.Database.Env...)
	}
	for _, e := range env {
		if e.FromContainer != "" {
			return "Its app test reads a setting from the container " + e.FromContainer + " on its own server, so this drill tests the data only. On a new server, that setting has to be given again."
		}
	}
	return ""
}

func (s *Server) recoveryDrillParams(jobID int64) (recoveryDrillParams, error) {
	var p recoveryDrillParams
	raw, err := s.store.JobParams(jobID)
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(raw, &p)
}

// recoveryDrillLease points a restore test at the backup the drill pinned.
func (s *Server) recoveryDrillLease(job *Job, src *Source, lease *protocol.Lease) error {
	p, err := s.recoveryDrillParams(job.ID)
	if err != nil {
		return err
	}
	lease.Kind, lease.SnapshotID, lease.ExpectedRoot = "drill", p.SnapshotID, p.Root
	if recoveryAppNote(src) != "" {
		lease.Source.Drill.AppTest = nil
	}
	return nil
}

// checkRecoveryDrill makes sure a proof describes the backup the drill pinned.
func (s *Server) checkRecoveryDrill(job *Job, st *proof.Statement, snapshotID string) (recoveryDrillParams, error) {
	p, err := s.recoveryDrillParams(job.ID)
	if err != nil {
		return p, err
	}
	var pred struct {
		ExpectedRoot string `json:"expectedRoot"`
	}
	if err := json.Unmarshal(st.Predicate, &pred); err != nil {
		return p, err
	}
	if snapshotID != p.SnapshotID || pred.ExpectedRoot != p.Root {
		return p, errors.New("the restore test doesn't describe the backup the recovery drill asked for")
	}
	return p, nil
}

// recordRecoveryProof notes an item's signed result in its drill.
func (s *Server) recordRecoveryProof(job *Job, row *ProofRow) {
	p, err := s.recoveryDrillParams(job.ID)
	if err != nil {
		return
	}
	rdMu.Lock()
	defer rdMu.Unlock()
	d, err := s.store.RecoveryDrill(p.DrillID)
	if err != nil || d.Finished != "" {
		return
	}
	for i := range d.Items {
		it := &d.Items[i]
		if it.JobID == job.ID {
			it.ProofID, it.RTOMs = row.ID, row.RTOMs
			it.Level = proof.LevelFailed
			if full, err := s.store.Proof(row.ID); err == nil {
				it.Level = full.Level
			}
		}
	}
	if err := s.store.saveRecoveryDrill(d); err != nil {
		s.log.Printf("recovery drill #%d: %v", d.ID, err)
	}
}

// recoveryJobDone updates the drill a finished job belongs to.
func (s *Server) recoveryJobDone(job *Job) {
	if job.Kind != recoveryDrillKind {
		return
	}
	if p, err := s.recoveryDrillParams(job.ID); err == nil {
		s.refreshRecoveryDrill(p.DrillID, time.Now())
	}
}

// refreshRecoveryDrill brings a drill's items up to date with their jobs and
// closes it when every item is done (or it ran out of time).
func (s *Server) refreshRecoveryDrill(id int64, now time.Time) {
	rdMu.Lock()
	defer rdMu.Unlock()
	d, err := s.store.RecoveryDrill(id)
	if err != nil || d.Finished != "" {
		return
	}
	created, _ := time.Parse(time.RFC3339Nano, d.Created)
	timedOut := now.Sub(created) > recoveryDrillTimeout
	done := true
	var first, last time.Time
	for i := range d.Items {
		it := &d.Items[i]
		if it.JobID == 0 {
			continue
		}
		j, err := s.store.Job(it.JobID)
		if err != nil {
			it.State, it.Error = "failed", "Its restore test job is gone."
			continue
		}
		if j.Started != nil && (first.IsZero() || j.Started.Before(first)) {
			first = *j.Started
		}
		if j.Finished != nil && j.Finished.After(last) {
			last = *j.Finished
		}
		switch j.State {
		case "queued", "running":
			if timedOut {
				s.store.failJob(j.ID, "the recovery drill didn't finish within 2 days")
				it.State, it.Error = "failed", fmt.Sprintf("It didn't finish within %s: is the server running the drill connected?", humanDur(recoveryDrillTimeout))
				continue
			}
			it.State, done = j.State, false
		case "succeeded":
			switch {
			case it.ProofID == 0:
				it.State, it.Error = "failed", "Its restore test finished without a signed result."
			case it.Level == proof.LevelFailed || it.Level == "":
				it.State, it.Error = "failed", "Its restore test failed: open its proof to see which check."
			default:
				it.State = "passed"
			}
		default:
			it.State = "failed"
			if it.Error == "" {
				it.Error = "Its restore test couldn't run: " + j.Error
			}
		}
	}
	if !done {
		_ = s.store.saveRecoveryDrill(d)
		return
	}
	passed := len(d.Items) > 0
	for _, it := range d.Items {
		passed = passed && it.State == "passed"
	}
	d.Passed, d.Finished = &passed, now.UTC().Format(time.RFC3339Nano)
	if !first.IsZero() && last.After(first) {
		d.TotalMs = last.Sub(first).Milliseconds()
	}
	s.finishRecoveryDrill(d)
}

// finishRecoveryDrill writes the closed drill to the ledger and alerts on a
// failure. Called with rdMu held.
func (s *Server) finishRecoveryDrill(d *RecoveryDrill) {
	a, _ := s.store.Agent(d.AgentID)
	name := fmt.Sprintf("server #%d", d.AgentID)
	if a != nil {
		name = a.Name
	}
	record, _ := json.Marshal(struct {
		Drill    int64               `json:"drill"`
		Server   string              `json:"server"`
		TesterID int64               `json:"testerId"`
		Passed   bool                `json:"passed"`
		TotalMs  int64               `json:"totalMs"`
		Items    []RecoveryDrillItem `json:"items"`
	}{d.ID, name, d.TesterID, *d.Passed, d.TotalMs, d.Items})
	if e, err := s.store.AppendLedger(recoveryDrillKind, fmt.Sprintf("drill#%d passed=%v", d.ID, *d.Passed), fmt.Sprintf("%x", jsonDigest(json.RawMessage(record))), name, nil); err == nil {
		d.LedgerSeq = e.Seq
	} else {
		s.log.Printf("recovery drill #%d: could not append to the ledger: %v", d.ID, err)
	}
	if err := s.store.saveRecoveryDrill(d); err != nil {
		s.log.Printf("recovery drill #%d: %v", d.ID, err)
		return
	}
	aid := d.AgentID
	if *d.Passed {
		s.resolve("recovery-drill-failed", nil, &aid)
		return
	}
	var bad []string
	for _, it := range d.Items {
		if it.State != "passed" {
			bad = append(bad, it.Name)
		}
	}
	s.alert("recovery-drill-failed", nil, &aid, fmt.Sprintf("The recovery drill of %s FAILED: %s didn't come back. If this server were lost today, those items might not be recoverable.", name, strings.Join(bad, ", ")))
}

// failJob closes a job that's waiting or running without its agent.
func (s *Store) failJob(id int64, msg string) {
	_, _ = s.db.Exec("UPDATE jobs SET state='failed', finished=?, error=?, lease_expires=NULL WHERE id=? AND state IN ('queued','running')", now(), msg, id)
}

// scheduleRecoveryDrills starts the drills servers have planned, and closes
// those that ran out of time.
func (s *Server) scheduleRecoveryDrills(now time.Time) {
	running, err := s.store.RecoveryDrills(-1, 100)
	if err != nil {
		s.log.Printf("recovery drills: %v", err)
		return
	}
	busy := map[int64]bool{}
	for _, d := range running {
		busy[d.AgentID] = true
		s.refreshRecoveryDrill(d.ID, now)
	}
	agents, err := s.store.Agents()
	if err != nil {
		return
	}
	for _, a := range agents {
		p := s.recoveryDrillPlan(a.ID)
		if p.EveryDays == 0 || busy[a.ID] || a.Revoked || a.Removed {
			continue
		}
		last, _ := s.store.RecoveryDrills(a.ID, 1)
		if len(last) > 0 {
			t, err := time.Parse(time.RFC3339Nano, last[0].Created)
			if err == nil && now.Sub(t) < time.Duration(p.EveryDays)*24*time.Hour {
				continue
			}
		}
		if _, err := s.startRecoveryDrill(a.ID, p.TesterID, "schedule", now); err != nil {
			s.alert("recovery-drill-failed", nil, &a.ID, fmt.Sprintf("The planned recovery drill of %s couldn't start: %v", a.Name, err))
		}
	}
}

// rehearsalWords sums up a server's latest finished recovery drill.
func (s *Server) rehearsalWords(agentID int64) string {
	drills, err := s.store.RecoveryDrills(agentID, 10)
	if err != nil {
		return ""
	}
	s.nameDrills(drills)
	for _, d := range drills {
		if d.Finished == "" || d.Passed == nil {
			continue
		}
		when := d.Finished
		if t, err := time.Parse(time.RFC3339Nano, d.Finished); err == nil {
			when = t.UTC().Format("2 Jan 2006")
		}
		ok := 0
		for _, it := range d.Items {
			if it.State == "passed" {
				ok++
			}
		}
		took := ""
		if d.TotalMs > 0 {
			took = " in " + humanDur(time.Duration(d.TotalMs)*time.Millisecond)
		}
		if *d.Passed {
			return fmt.Sprintf("the recovery drill on %s brought all %d items back on %s%s, from storage alone.", when, len(d.Items), d.TesterName, took)
		}
		return fmt.Sprintf("the recovery drill on %s FAILED: %d of %d items came back on %s. Fix the others before you rely on this plan.", when, ok, len(d.Items), d.TesterName)
	}
	return "no recovery drill has run yet. Run one from the Servers page to rehearse this plan on another server."
}

// --- API -----------------------------------------------------------------------

func (s *Server) handleRecoveryDrills(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if _, err := s.store.Agent(id); err != nil {
		writeErr(w, 404, errors.New("server not found"))
		return
	}
	drills, err := s.store.RecoveryDrills(id, 10)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	s.nameDrills(drills)
	writeJSON(w, 200, map[string]any{"plan": s.recoveryDrillPlan(id), "drills": drills})
}

func (s *Server) nameDrills(drills []RecoveryDrill) {
	names := map[int64]string{}
	if agents, err := s.store.Agents(); err == nil {
		for _, a := range agents {
			names[a.ID] = a.Name
		}
	}
	for i := range drills {
		drills[i].AgentName, drills[i].TesterName = names[drills[i].AgentID], names[drills[i].TesterID]
	}
}

func (s *Server) handleStartRecoveryDrill(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	var req struct {
		TesterID int64 `json:"testerId"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	d, err := s.startRecoveryDrill(id, req.TesterID, "manual", time.Now())
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s.audit(s.actor(r), "recovery-drill", fmt.Sprintf("started drill #%d", d.ID))
	writeJSON(w, 200, d)
}

func (s *Server) handleSetRecoveryDrillPlan(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	a, err := s.store.Agent(id)
	if err != nil {
		writeErr(w, 404, errors.New("server not found"))
		return
	}
	var p RecoveryDrillPlan
	if err := readJSON(r, &p); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !recoveryDrillEvery[p.EveryDays] {
		writeErr(w, 400, errors.New("run it every 30 or 90 days, or only when you start it"))
		return
	}
	if p.EveryDays > 0 {
		if p.TesterID == id {
			writeErr(w, 400, errors.New("choose another server to run the drill on: it acts out this one being lost"))
			return
		}
		if t, err := s.store.Agent(p.TesterID); err != nil || t.Revoked || t.Removed {
			writeErr(w, 400, errors.New("choose a connected server to run the drill on"))
			return
		}
	}
	b, _ := json.Marshal(p)
	if err := s.store.SetSetting(recoveryPlanKey(id), string(b)); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.audit(s.actor(r), "recovery-drill-plan", fmt.Sprintf("server %q: every %d days on server #%d", a.Name, p.EveryDays, p.TesterID))
	writeJSON(w, 200, p)
}
