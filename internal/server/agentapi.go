package server

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/chmuzamil/backupproof/internal/drill"
	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/protocol"
)

const leaseDuration = 3 * time.Minute

type agentCtxKey struct{}

func (s *Server) agentAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, err := s.agentFromRequest(r)
		if err != nil {
			if !errors.Is(err, errSessionsOnly) {
				err = errors.New("unknown or revoked agent")
			}
			writeErr(w, http.StatusUnauthorized, err)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), agentCtxKey{}, a)))
	}
}

func agentFrom(r *http.Request) *Agent { return r.Context().Value(agentCtxKey{}).(*Agent) }

func (s *Server) agentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/agent/enroll", s.handleEnroll)
	mux.HandleFunc("POST /api/agent/session", s.handleAgentSession)
	mux.HandleFunc("POST /api/agent/identify", s.handleIdentify)
	mux.HandleFunc("POST /api/agent/poll", s.agentAuth(s.handlePoll))
	mux.HandleFunc("POST /api/agent/standby", s.agentAuth(s.handleStandby))
	mux.HandleFunc("POST /api/agent/offline", s.agentAuth(s.handleOffline))
	mux.HandleFunc("POST /api/agent/jobs/{id}/log", s.agentAuth(s.handleJobLog))
	mux.HandleFunc("POST /api/agent/jobs/{id}/attest", s.agentAuth(s.handleAttest))
	mux.HandleFunc("POST /api/agent/jobs/{id}/finish", s.agentAuth(s.handleFinish))
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req protocol.EnrollRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if req.Name == "" {
		req.Name = req.Hostname
	}
	id, tok, err := s.store.Enroll(req.Token, Agent{Name: req.Name, Hostname: req.Hostname, OS: req.OS, Version: req.Version, PublicKey: req.PublicKey, Docker: req.Docker})
	if err != nil {
		time.Sleep(500 * time.Millisecond)
		writeErr(w, 403, err)
		return
	}
	pk, _ := proof.ParsePublicKey(req.PublicKey)
	s.audit("agent:"+req.Name, "enroll", fmt.Sprintf("agent #%d host=%s os=%s key=%s", id, req.Hostname, req.OS, pk.KeyID))
	writeJSON(w, 200, protocol.EnrollResponse{AgentID: id, AgentToken: tok, ServerKey: s.key.Public().String()})
}

func (s *Server) waiter(agentID int64) chan struct{} {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	ch, ok := s.waiters[agentID]
	if !ok {
		ch = make(chan struct{}, 1)
		s.waiters[agentID] = ch
	}
	return ch
}

// wake interrupts an agent's long poll so manual runs start immediately.
func (s *Server) wake(agentID int64) {
	select {
	case s.waiter(agentID) <- struct{}{}:
	default:
	}
}

// handlePoll long-polls for up to 25s and returns a lease or 204.
func (s *Server) handlePoll(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	var req protocol.PollRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.store.TouchAgent(a.ID, req.Version, req.Docker); err != nil {
		s.log.Printf("agent #%d: could not record heartbeat: %v", a.ID, err)
	}
	deadline := time.NewTimer(25 * time.Second)
	defer deadline.Stop()
	for {
		job, err := s.store.LeaseJob(a.ID, leaseDuration, a.Limits.open(time.Now()))
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		if job != nil {
			lease, err := s.buildLease(job)
			if err != nil {
				if ferr := s.store.FinishJob(job.ID, a.ID, false, err.Error(), nil); ferr != nil {
					s.log.Printf("job #%d: could not record failure: %v", job.ID, ferr)
				}
				if job.Kind == recoveryDrillKind {
					s.recoveryJobDone(job) // the drill reports it
					continue
				}
				sid := job.SourceID
				s.alert(failKind(job.Kind), &sid, nil, fmt.Sprintf("A %s couldn't start: %v", plainKind(job.Kind), err))
				continue
			}
			writeJSON(w, 200, lease)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-s.waiter(a.ID):
		case <-time.After(5 * time.Second):
		}
	}
}

func (s *Server) buildLease(job *Job) (*protocol.Lease, error) {
	src, err := s.store.SourceWithSecrets(job.SourceID)
	if err != nil {
		return nil, err
	}
	repo, sec, err := s.store.Repository(src.RepoID)
	if err != nil {
		return nil, err
	}
	verified, err := s.store.VerifiedSnapshots(src.ID)
	if err != nil {
		return nil, fmt.Errorf("listing restore-tested snapshots: %w", err)
	}
	spec := src.Spec
	if job.Kind == "drill" || job.Kind == copyDrillKind || job.Kind == recoveryDrillKind {
		spec = spec.Redacted() // a restore test only touches the storage and its own sandbox
	}
	if spec.PITR != nil {
		p := *spec.PITR
		p.Slot = pitrSlot(src.ID)
		spec.PITR = &p
	}
	lease := &protocol.Lease{
		JobID: job.ID, Kind: job.Kind, Source: spec, Repository: repo.Backend, RepoID: repo.ID,
		Password: sec.Password, Creds: sec.Credentials, Retention: src.Retention,
		Verified: verified, TSAs: s.tsaURLs(), LeaseSecs: int(leaseDuration.Seconds()),
	}
	if lim, err := s.store.AgentLimits(job.AgentID); err == nil {
		lease.UploadBps, lease.DownloadBps = int64(lim.UploadKBps)*1024, int64(lim.DownloadKBps)*1024
		lease.Concurrency, lease.MaxInflight = lim.Concurrency, int64(lim.MaxInflightMB)<<20
	}
	if head, _ := s.store.LedgerHead(); head != nil {
		lease.SampleSeed = head.Hash
	}
	if job.Kind == "drill" {
		id, root, err := s.attestedSnapshot(src.ID)
		if err != nil {
			return nil, err
		}
		lease.SnapshotID, lease.ExpectedRoot = id, root
	}
	if job.Kind == "backup" {
		if keep := s.pitrProtect(src); len(keep) > 0 {
			lease.PITR = &protocol.PITRLease{Protect: keep}
		}
	}
	if job.Kind == logsKind {
		if err := s.logsLease(job, src, lease); err != nil {
			return nil, err
		}
	}
	if restoreKind(job.Kind) {
		if err := s.restoreLease(job, lease); err != nil {
			return nil, err
		}
	}
	if job.Kind == "copy" {
		if err := s.copyLease(job, src, lease); err != nil {
			return nil, err
		}
	}
	if job.Kind == copyDrillKind {
		if err := s.copyDrillLease(job, src, lease); err != nil {
			return nil, err
		}
	}
	if job.Kind == recoveryDrillKind {
		if err := s.recoveryDrillLease(job, src, lease); err != nil {
			return nil, err
		}
	}
	if job.Kind == "drill" || job.Kind == recoveryDrillKind {
		s.pitrDrillLogs(src, lease)
	}
	if job.Kind == "check" {
		if rid := s.checkRepo(job.ID, src); rid != src.RepoID {
			repo, sec, err := s.store.Repository(rid)
			if err != nil {
				return nil, err
			}
			lease.Repository, lease.RepoID, lease.Password, lease.Creds = repo.Backend, repo.ID, sec.Password, sec.Credentials
		}
	}
	return lease, nil
}

func (s *Server) handleJobLog(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	var req protocol.LogRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	a := agentFrom(r)
	if err := s.store.TouchAgent(a.ID, a.Version, a.Docker); err != nil {
		s.log.Printf("agent #%d: could not record heartbeat: %v", a.ID, err)
	}
	if err := s.store.ExtendLease(id, a.ID, leaseDuration, req.Lines); errors.Is(err, errLeaseLost) {
		writeErr(w, 409, err) // tells the agent to cancel the job
		return
	} else if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleAttest verifies an agent-signed attestation, checks it describes the
// leased job's source, and appends it to the ledger atomically with the
// proof row. Agents cannot forge evidence for sources they were not given.
func (s *Server) handleAttest(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	a := agentFrom(r)
	job, err := s.store.Job(id)
	if err != nil || job.AgentID != a.ID || job.State != "running" {
		writeErr(w, 409, errors.New("job is not running on this agent"))
		return
	}
	var req protocol.AttestRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if req.Envelope == nil {
		writeErr(w, 400, errors.New("envelope required"))
		return
	}
	pk, err := proof.ParsePublicKey(a.PublicKey)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if _, err := req.Envelope.Verify([]proof.PublicKey{pk}); err != nil {
		writeErr(w, 400, fmt.Errorf("attestation signature: %w", err))
		return
	}
	st, err := proof.ParseStatement(req.Envelope)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	src, err := s.store.Source(job.SourceID)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	var pred struct {
		Source     string        `json:"source"`
		SnapshotID string        `json:"snapshotId"`
		RepoID     string        `json:"repoId"`
		Passed     *bool         `json:"passed"`
		RTOMs      *int64        `json:"rtoMs"`
		Checks     []proof.Check `json:"checks"`
	}
	if err := json.Unmarshal(st.Predicate, &pred); err != nil {
		writeErr(w, 400, fmt.Errorf("attestation predicate: %w", err))
		return
	}
	wantType := map[string]string{"backup": proof.PredicateBackup, "drill": proof.PredicateDrill, "copy": proof.PredicateCopy}[req.Kind]
	agentKind := job.Kind
	if job.Kind == copyDrillKind || job.Kind == recoveryDrillKind {
		agentKind = "drill" // agents run these as ordinary restore tests
	}
	if job.Kind == logsKind {
		agentKind = "backup" // a change-log copy is signed like a backup
	}
	if st.PredicateType != wantType || req.Kind != agentKind {
		writeErr(w, 400, errors.New("attestation kind does not match job"))
		return
	}
	if pred.Source != src.Name || pred.SnapshotID != req.SnapshotID {
		writeErr(w, 400, errors.New("attestation does not describe this job's source"))
		return
	}
	passed := true
	if req.Kind == "drill" {
		passed = pred.Passed != nil && *pred.Passed
	}
	if req.Timestamp != nil {
		env, _ := json.Marshal(req.Envelope)
		if _, err := req.Timestamp.Verify(env, nil); err != nil {
			req.Timestamp = nil // keep the proof, drop an invalid timestamp
		}
	}
	repoRow := src.RepoID
	if req.Kind == "copy" {
		// A copy must hold exactly the data of a backup this server verified.
		var cp struct {
			FromSnapshotID string `json:"fromSnapshotId"`
		}
		_ = json.Unmarshal(st.Predicate, &cp)
		root, err := s.attestedRoot(src.ID, cp.FromSnapshotID)
		if err != nil || len(st.Subject) == 0 || st.Subject[0].Digest["blake3"] != root {
			writeErr(w, 400, errors.New("the copy's content root doesn't match the backup it says it copies"))
			return
		}
		if src.CopyRepoID == nil {
			writeErr(w, 400, errors.New("this item has no second storage"))
			return
		}
		repoRow = *src.CopyRepoID
	}
	recordKind := req.Kind
	if job.Kind == copyDrillKind {
		p, err := s.checkCopyDrill(job, st, req.SnapshotID)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		repoRow, recordKind = p.RepoID, copyDrillKind
	}
	if job.Kind == recoveryDrillKind {
		if _, err := s.checkRecoveryDrill(job, st, req.SnapshotID); err != nil {
			writeErr(w, 400, err)
			return
		}
		recordKind = recoveryDrillKind
	}
	if job.Kind == logsKind {
		recordKind = logsKind
	}
	if err := s.store.SetRepoID(repoRow, pred.RepoID); err != nil {
		s.log.Printf("repository #%d: could not record repository ID: %v", repoRow, err)
	}
	sid := src.ID
	row := &ProofRow{Kind: recordKind, SourceID: &sid, SourceName: src.Name, SnapshotID: req.SnapshotID, Passed: passed,
		RTOMs: pred.RTOMs, Envelope: req.Envelope, Timestamp: req.Timestamp, Signer: a.Name + " (" + pk.KeyID + ")"}
	entry, err := s.store.AppendLedger(recordKind, req.SnapshotID, req.Envelope.Digest(), src.Name, func(tx *sql.Tx, e proof.LedgerEntry) error {
		row.LedgerSeq = e.Seq
		return insertProof(tx, row)
	})
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if job.Kind == "backup" || job.Kind == logsKind {
		s.recordPITRProof(job, src, req.SnapshotID, st)
	}
	if job.Kind == copyDrillKind {
		s.copyDrillOutcome(src, passed, pred.Checks)
	} else if job.Kind == recoveryDrillKind {
		s.recordRecoveryProof(job, row)
	} else if req.Kind == "drill" {
		if passed {
			s.resolve("drill-failed", &sid, nil)
			s.appTestOutcome(src, pred.Checks)
		} else {
			if storageOnlyFailure(pred.Checks) {
				// Storage wouldn't hand data over: nothing was found wrong with
				// the backup, so say so and try again soon.
				s.alert("drill-failed", &sid, nil, fmt.Sprintf("%s: the restore test couldn't read part of the backup from storage (the storage service kept returning errors). Nothing was found damaged; it runs again within the hour.", src.Name))
				s.retryDrillSoon(src)
			} else if drill.LimitOnlyFailure(pred.Checks) {
				// The server running the test ran out of memory or disk: the
				// backup isn't proven this time, but nothing was found wrong.
				s.alert("drill-failed", &sid, nil, fmt.Sprintf("%s: the restore test couldn't finish because the server running it ran out of memory or disk space. Nothing was found wrong with the backup, but it isn't proven until a test passes. The item's latest restore test says what to change.", src.Name))
			} else {
				s.alert("drill-failed", &sid, nil, fmt.Sprintf("%s: the restore test FAILED. The backup may not be usable.", src.Name))
			}
		}
	}
	writeJSON(w, 200, entry)
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (s *Server) handleFinish(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	a := agentFrom(r)
	var req protocol.FinishRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	job, err := s.store.Job(id)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	var prevBackup *Job
	if job.Kind == "backup" {
		prevBackup = s.store.LastJob(job.SourceID, "backup", "succeeded")
	}
	if err := s.store.FinishJob(id, a.ID, req.OK, req.Error, req.Result); err != nil {
		writeErr(w, 409, err)
		return
	}
	sid := job.SourceID
	if restoreKind(job.Kind) {
		// A restore is watched by the person who started it; its outcome is
		// recorded, but it isn't an ongoing problem with the item.
		res := "finished"
		if !req.OK {
			res = "failed: " + req.Error
		}
		s.audit("server "+a.Name, job.Kind+"-done", fmt.Sprintf("job #%d %s", id, res))
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if job.Kind == recoveryDrillKind {
		// Rehearsals don't raise an item's alerts: the drill reports them.
		s.recoveryJobDone(job)
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	s.jobOutcome(job.Kind, sid, req.OK, req.Error)
	if job.Kind == logsKind {
		s.logsJobDone(job, req.OK, req.Result)
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if job.Kind == "backup" && req.OK {
		s.backupFindings(sid, prevBackup, req.Result)
		if src, err := s.store.Source(sid); err == nil {
			s.checkPITRGap(src)
		}
	}
	// Every successful backup of an item with a second storage is copied there.
	if job.Kind == "backup" && req.OK {
		s.queueCopy(sid, req.Result)
	}
	// The first successful backup of a source is immediately restore-tested,
	// so new users see "Restore tested ✓" without waiting for the schedule.
	if job.Kind == "backup" && req.OK && s.store.LastProof(sid, "drill", false) == nil {
		if src, err := s.store.Source(sid); err == nil {
			if _, err := s.store.EnqueueJob("drill", sid, src.DrillAgent(), "first-backup"); err == nil {
				s.wake(src.DrillAgent())
			}
		}
	}
	if job.Kind == "check" {
		s.recordCheck(id, sid, req.OK, req.Result)
		digest := fmt.Sprintf("%x", jsonDigest(req.Result))
		if _, err := s.store.AppendLedger("check", fmt.Sprintf("source#%d job#%d ok=%v", sid, id, req.OK), digest, "", nil); err != nil {
			s.log.Printf("job #%d: could not append check to ledger: %v", id, err)
		}
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// attestedSnapshot returns the newest snapshot of a source for which the
// server holds a backup attestation it verified against the source's agent
// key, together with the content root that attestation commits to.
func (s *Server) attestedSnapshot(sourceID int64) (string, string, error) {
	last := s.store.LastProof(sourceID, "backup", false)
	if last == nil {
		return "", "", errors.New("there is no verified backup to restore-test yet")
	}
	return s.proofRoot(last)
}

// proofRoot returns a proof's snapshot and the content root it commits to.
func (s *Server) proofRoot(last *ProofRow) (string, string, error) {
	p, err := s.store.Proof(last.ID)
	if err != nil {
		return "", "", err
	}
	st, err := proof.ParseStatement(p.Envelope)
	if err != nil {
		return "", "", err
	}
	root := st.Subject[0].Digest["blake3"]
	if root == "" {
		return "", "", errors.New("the proof has no content root")
	}
	return p.SnapshotID, root, nil
}

// handleIdentify signs an agent's challenge with the dashboard's key, so an
// agent moving to a new address can check it's the same dashboard before it
// sends its login there.
func (s *Server) handleIdentify(w http.ResponseWriter, r *http.Request) {
	var req protocol.IdentifyRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if len(req.Nonce) < 16 || len(req.Nonce) > 64 {
		writeErr(w, 400, errors.New("the challenge must be 16 to 64 bytes"))
		return
	}
	writeJSON(w, 200, protocol.IdentifyResponse{
		ServerKey: s.key.Public().String(),
		Signature: ed25519.Sign(s.key.Private, protocol.IdentifyMessage(req.Nonce)),
	})
}
