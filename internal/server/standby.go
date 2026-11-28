package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/chmuzamil/backupproof/internal/protocol"
)

// Backups don't stop when the dashboard does. Each agent keeps, in memory,
// its items' backup settings and the times their next backups are due
// (standby). If the dashboard can't be reached when one is due, the agent
// runs it itself and keeps the outcome and the signed proofs. When the
// dashboard is back the agent reports them (offline report), and they are
// checked and recorded exactly as a job's would be: the agent's signature,
// the item, the ledger entry, the alerts that follow.

// standbyHorizon is how far ahead due times are sent.
const standbyHorizon = 8 * 24 * time.Hour

func (s *Server) handleStandby(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	sources, err := s.store.Sources()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	now := time.Now()
	resp := protocol.StandbyResponse{Items: []protocol.StandbyItem{}}
	for _, src := range sources {
		if src.AgentID != a.ID || !src.Enabled || src.BackupCron == "manual" || src.Spec.Kind == "import" {
			continue
		}
		if _, err := ParseSchedule(src.BackupCron); err != nil {
			continue
		}
		lease, err := s.buildLease(&Job{Kind: "backup", SourceID: src.ID, AgentID: a.ID})
		if err != nil {
			s.log.Printf("standby for %s: %v", src.Name, err)
			continue
		}
		item := protocol.StandbyItem{SourceID: src.ID, Lease: *lease}
		for t := now; len(item.Runs) < 200; {
			t = nextRun(src.BackupCron, src.Name, t)
			if t.Sub(now) > standbyHorizon {
				break
			}
			item.Runs = append(item.Runs, t.UTC())
		}
		resp.Items = append(resp.Items, item)
	}
	writeJSON(w, 200, resp)
}

// handleOffline records a backup an agent ran while the dashboard was down.
func (s *Server) handleOffline(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	var rep protocol.OfflineReport
	if err := readJSON(r, &rep); err != nil {
		writeErr(w, 400, err)
		return
	}
	if rep.ID == "" || len(rep.ID) > 64 || strings.ContainsAny(rep.ID, " \n") {
		writeErr(w, 400, errors.New("the report needs an id"))
		return
	}
	src, err := s.store.Source(rep.SourceID)
	if err != nil || src.AgentID != a.ID {
		writeErr(w, 403, errors.New("that item doesn't run on this server"))
		return
	}
	trigger := "offline:" + rep.ID
	var seen int
	if err := s.store.db.QueryRow("SELECT count(*) FROM jobs WHERE source_id=? AND trigger=?", src.ID, trigger).Scan(&seen); err != nil {
		writeErr(w, 500, err)
		return
	}
	if seen > 0 {
		writeJSON(w, 200, map[string]any{"ok": true, "already": true})
		return
	}
	at := func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
	res, err := s.store.db.Exec("INSERT INTO jobs(kind,source_id,agent_id,state,trigger,created,started,lease_expires,log) VALUES('backup',?,?,'running',?,?,?,?,?)",
		src.ID, a.ID, trigger, at(rep.Due), at(rep.Started), at(time.Now().Add(time.Hour)),
		fmt.Sprintf("%s the dashboard couldn't be reached when this backup was due, so %s ran it on its own and reported it at %s.\n%s",
			rep.Started.Local().Format("15:04:05"), a.Name, time.Now().Local().Format("Jan 2 15:04"), limitLog(rep.Log)))
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	jobID, _ := res.LastInsertId()

	// The proofs and the outcome go through the same checks as a job's.
	call := func(h http.HandlerFunc, path string, body any) (int, string) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequestWithContext(r.Context(), "POST", path, strings.NewReader(string(b)))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("id", strconv.FormatInt(jobID, 10))
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	fin := protocol.FinishRequest{OK: rep.OK, Error: rep.Error, Result: rep.Result}
	for _, rec := range rep.Records {
		if code, body := call(s.handleAttest, "/attest", rec); code != 200 {
			fin = protocol.FinishRequest{OK: false, Error: "its proof was rejected: " + body}
			break
		}
	}
	if code, body := call(s.handleFinish, "/finish", fin); code != 200 {
		writeErr(w, 500, fmt.Errorf("recording the backup: %s", body))
		return
	}
	if _, err := s.store.db.Exec("UPDATE jobs SET finished=? WHERE id=?", at(rep.Finished), jobID); err != nil {
		s.log.Printf("job #%d: could not record when it finished: %v", jobID, err)
	}
	// It was this due time's backup: the scheduler doesn't run it again.
	if src.NextBackup != nil && !src.NextBackup.After(rep.Finished) && src.NextDrill != nil {
		if err := s.store.SetNextRuns(src.ID, nextRun(src.BackupCron, src.Name, time.Now()), *src.NextDrill); err != nil {
			s.log.Printf("%s: could not save next run times: %v", src.Name, err)
		}
	}
	s.audit("server "+a.Name, "offline-backup", fmt.Sprintf("item %q: backup due %s ran while the dashboard was down (job #%d, ok=%v)",
		src.Name, rep.Due.Local().Format("Jan 2 15:04"), jobID, fin.OK))
	writeJSON(w, 200, map[string]any{"ok": true, "jobId": jobID})
}

func limitLog(s string) string {
	const max = 200000
	if len(s) > max {
		return s[len(s)-max:]
	}
	return s
}
