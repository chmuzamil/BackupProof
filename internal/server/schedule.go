package server

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/chmuzamil/backupproof/internal/engine"
	"github.com/chmuzamil/backupproof/internal/errreport"
	"github.com/chmuzamil/backupproof/internal/proof"
)

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// ParseSchedule accepts 5-field cron expressions and descriptors such as
// "@daily", "@hourly" or "@every 6h".
// never is the schedule of "manual" sources (e.g. one-off imports).
type never struct{}

func (never) Next(t time.Time) time.Time { return t.AddDate(100, 0, 0) }

func ParseSchedule(expr string) (cron.Schedule, error) {
	if expr == "manual" {
		return never{}, nil
	}
	if expr == "" {
		return nil, fmt.Errorf("schedule is required")
	}
	return cronParser.Parse(expr)
}

// jitter spreads sources sharing a schedule over up to 10 minutes,
// deterministically per source, to avoid thundering herds on storage.
func jitter(name string) time.Duration {
	h := fnv.New32a()
	h.Write([]byte(name))
	return time.Duration(h.Sum32()%600) * time.Second
}

func nextRun(expr, name string, after time.Time) time.Time {
	s, err := ParseSchedule(expr)
	if err != nil {
		return after.Add(24 * time.Hour)
	}
	return s.Next(after).Add(jitter(name))
}

// schedulerLoop enqueues due backups and drills, expires dead leases and
// runs the watchdog.
func (s *Server) schedulerLoop(ctx context.Context) {
	defer errreport.Recover()
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		s.tick(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) tick(now time.Time) {
	expired, err := s.store.ExpireLeases()
	if err != nil {
		s.log.Printf("scheduler: expiring leases: %v", err)
	}
	for _, j := range expired {
		if restoreKind(j.Kind) {
			s.audit("scheduler", j.Kind+"-done", fmt.Sprintf("job #%d failed: the server running it stopped responding", j.ID))
			continue
		}
		if j.Kind == recoveryDrillKind {
			s.recoveryJobDone(&j)
			continue
		}
		sid := j.SourceID
		s.alert(failKind(j.Kind), &sid, nil, fmt.Sprintf("A %s stopped because the server running it stopped responding.", plainKind(j.Kind)))
	}
	sources, err := s.store.Sources()
	if err != nil {
		s.log.Printf("scheduler: %v", err)
		return
	}
	for _, src := range sources {
		if !src.Enabled {
			continue
		}
		nb, nd := src.NextBackup, src.NextDrill
		if nb == nil || nd == nil {
			b, d := nextRun(src.BackupCron, src.Name, now), nextRun(src.DrillCron, src.Name+"/drill", now)
			if err := s.store.SetNextRuns(src.ID, b, d); err != nil {
				s.log.Printf("%s: could not save next run times: %v", src.Name, err)
			}
			continue
		}
		changed := false
		b, d := *nb, *nd
		if !now.Before(b) {
			if _, err := s.store.EnqueueJob("backup", src.ID, src.AgentID, "schedule"); err == nil {
				s.log.Printf("scheduled backup for %s", src.Name)
			}
			b, changed = nextRun(src.BackupCron, src.Name, now), true
		}
		if !now.Before(d) {
			if _, err := s.store.EnqueueJob("drill", src.ID, src.DrillAgent(), "schedule"); err == nil {
				s.log.Printf("scheduled restore drill for %s", src.Name)
			}
			d, changed = nextRun(src.DrillCron, src.Name+"/drill", now), true
		}
		if changed {
			if err := s.store.SetNextRuns(src.ID, b, d); err != nil {
				s.log.Printf("%s: could not save next run times: %v", src.Name, err)
			}
		}
	}
	s.watchdog(now, sources)
	s.scheduleChecks(now, sources)
	s.scheduleCopyTests(now, sources)
	s.scheduleRecoveryDrills(now)
	s.schedulePITR(now, sources)
	s.scheduleDashboardBackup(now)
	s.scheduleCheckpoint(now)
	s.maybeSendWeeklyReport(now)
	s.retryNotifications(now)
	s.remindOpenAlerts(now)
	s.heartbeat()
}

// agentOfflineAfter is how long a server can stay silent before it counts as offline.
const agentOfflineAfter = 10 * time.Minute

// watchdog is the dead-man's switch: it alerts on what did NOT happen —
// overdue backups, stale proofs and silent agents — which job-level failure
// alerts can never catch.
func (s *Server) watchdog(now time.Time, sources []Source) {
	for _, src := range sources {
		id := src.ID
		if !src.Enabled {
			for _, kind := range []string{"backup-overdue", "proof-stale", "rpo-missed", "rto-missed"} {
				s.resolve(kind, &id, nil)
			}
			continue
		}
		s.watchRecovery(src, now)
		sched, err := ParseSchedule(src.BackupCron)
		if err != nil || src.BackupCron == "manual" {
			s.resolve("backup-overdue", &id, nil)
			s.resolve("proof-stale", &id, nil)
			continue
		}
		created, _ := time.Parse(time.RFC3339Nano, src.Created)
		last := s.store.LastProof(src.ID, "backup", false)
		var lastAt time.Time
		if last != nil {
			lastAt, _ = time.Parse(time.RFC3339Nano, last.Created)
		}
		// Measured from the first run due after the last backup, so a gap in
		// the schedule, such as a weekend, doesn't count as lateness.
		from := lastAt
		if from.IsZero() {
			from = created
		}
		due := sched.Next(from)
		interval := sched.Next(due).Sub(due)
		if now.Sub(due) > interval/2+15*time.Minute {
			msg := fmt.Sprintf("%s: no backup for %s (it should run every %s).", src.Name, since(lastAt, created, now), humanDur(interval))
			s.alert("backup-overdue", &id, nil, msg)
		} else {
			s.resolve("backup-overdue", &id, nil)
		}

		maxAge := time.Duration(src.ProofMaxAgeHours) * time.Hour
		lp := s.store.LastProof(src.ID, "drill", true)
		var proofAt time.Time
		if lp != nil {
			proofAt, _ = time.Parse(time.RFC3339Nano, lp.Created)
		}
		if proofAt.IsZero() && now.Sub(created) > maxAge || !proofAt.IsZero() && now.Sub(proofAt) > maxAge {
			s.alert("proof-stale", &id, nil, fmt.Sprintf("%s: not restore-tested for %s (should be at least every %s).", src.Name, since(proofAt, created, now), humanDur(maxAge)))
		} else {
			s.resolve("proof-stale", &id, nil)
		}
	}
	agents, _ := s.store.Agents()
	for _, a := range agents {
		aid := a.ID
		if a.Revoked {
			continue
		}
		created, _ := time.Parse(time.RFC3339Nano, a.Created)
		if a.LastSeen != nil && now.Sub(*a.LastSeen) > agentOfflineAfter {
			s.alert("agent-offline", nil, &aid, fmt.Sprintf("The server '%s' hasn't been in touch since %s. Is it switched on?", a.Name, a.LastSeen.Local().Format("Jan 2, 15:04")))
		} else if a.LastSeen == nil && !created.IsZero() && now.Sub(created) > agentOfflineAfter {
			s.alert("agent-offline", nil, &aid, fmt.Sprintf("The server '%s' was added %s ago but has never been in touch. Is its agent running?", a.Name, humanDur(now.Sub(created))))
		} else {
			s.resolve("agent-offline", nil, &aid)
		}
	}
}

func since(last, created, now time.Time) string {
	if last.IsZero() {
		return humanDur(now.Sub(created)) + " (never done)"
	}
	return humanDur(now.Sub(last))
}

func plainKind(k string) string {
	return map[string]string{"backup": "backup", "drill": "restore test", "check": "storage check", "copy": "copy to the second storage", copyDrillKind: "restore test of the second copy", recoveryDrillKind: "recovery drill", logsKind: "copy of the change log"}[k]
}

// failKind is the alert a failed job of this kind raises. Each kind has its
// own, closed only when the same kind of job succeeds again: a successful
// backup says nothing about a failed storage check or copy.
func failKind(jobKind string) string {
	switch jobKind {
	case "check":
		return "check-failed"
	case "copy":
		return "copy-failed"
	case "drill":
		return "drill-failed"
	case copyDrillKind:
		return "copy-drill-failed"
	case logsKind:
		return "pitr-failed"
	}
	return "job-failed"
}

// storageOnlyFailure reports a restore test that failed only because the
// storage service wouldn't hand data over: the restore check failed with
// engine.ErrUnreadable and no other check failed.
func storageOnlyFailure(checks []proof.Check) bool {
	unreadable := false
	for _, c := range checks {
		switch {
		case c.Passed:
		case c.Name == "restore-from-storage" && strings.Contains(c.Detail, engine.ErrUnreadable.Error()):
			unreadable = true
		default:
			return false
		}
	}
	return unreadable
}

// appTestFailed reports a restore test in which the app didn't come back up.
func appTestFailed(checks []proof.Check) bool {
	for _, c := range checks {
		if !c.Passed && proof.IsAppCheck(c.Name) {
			return true
		}
	}
	return false
}

// appTestOutcome raises or clears the app test's own alert after a restore test
// that passed. The backup still counts as restore-tested either way.
func (s *Server) appTestOutcome(src *Source, checks []proof.Check) {
	id := src.ID
	if appTestFailed(checks) {
		s.alert("app-test-failed", &id, nil, fmt.Sprintf("%s: the data restored and passed its checks, so the backup still counts as restore-tested, but the app didn't come back up in the test.", src.Name))
		return
	}
	s.resolve("app-test-failed", &id, nil)
}

// lastChecks reads the checks of a restore-test proof.
func lastChecks(p *ProofRow) []proof.Check {
	var pred struct {
		Checks []proof.Check `json:"checks"`
	}
	_ = json.Unmarshal(p.Predicate, &pred)
	return pred.Checks
}

// retryDrillSoon brings the item's next restore test forward to within the
// hour, after one that storage errors kept from finishing.
func (s *Server) retryDrillSoon(src *Source) {
	next := time.Now().Add(time.Hour)
	if src.NextDrill != nil && src.NextDrill.Before(next) {
		return
	}
	if err := s.store.SetNextDrill(src.ID, next); err != nil {
		s.log.Printf("restore test of %s: rescheduling: %v", src.Name, err)
	}
}

// jobOutcome raises or closes the alert for a finished job.
func (s *Server) jobOutcome(jobKind string, sourceID int64, ok bool, errMsg string) {
	kind := failKind(jobKind)
	if ok {
		s.resolve(kind, &sourceID, nil)
		return
	}
	name := ""
	if src, err := s.store.Source(sourceID); err == nil {
		name = src.Name + ": "
	}
	s.alert(kind, &sourceID, nil, fmt.Sprintf("%sthe %s failed: %s", name, plainKind(jobKind), errMsg))
}
