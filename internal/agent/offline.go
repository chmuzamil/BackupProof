package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/chmuzamil/backupproof/internal/errreport"
	"github.com/chmuzamil/backupproof/internal/ops"
	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/protocol"
)

// Backing up while the dashboard is down (see the server's standby.go). The
// backup settings are kept in memory only, never written to disk: they hold
// the storage password. What a backup run on its own leaves behind until the
// dashboard is back is its log, outcome and signed proofs, in offline/.

const (
	// standbyRefresh is how often the backup settings and due times are fetched.
	standbyRefresh = 10 * time.Minute
	// offlineGrace is how long past a due time the dashboard has to be
	// unreachable before the agent runs that backup itself.
	offlineGrace = 10 * time.Minute
)

type standby struct {
	mu        sync.Mutex
	items     []protocol.StandbyItem
	fetched   time.Time
	contact   time.Time       // the last time the dashboard answered
	handled   map[string]bool // "<item>@<due>" already run here or left to the dashboard
	unsupport bool            // the dashboard has no standby (older than 0.8)
}

// inTouch is called after each answer from the dashboard: it refreshes the
// standby settings when they're old and sends any reports waiting.
func (a *Agent) inTouch(ctx context.Context) {
	a.sb.mu.Lock()
	a.sb.contact = time.Now()
	stale := time.Since(a.sb.fetched) > standbyRefresh && !a.sb.unsupport
	a.sb.mu.Unlock()
	if stale {
		a.refreshStandby(ctx)
	}
	a.sendOffline(ctx)
}

func (a *Agent) refreshStandby(ctx context.Context) {
	var resp protocol.StandbyResponse
	code, err := a.c.post(ctx, "/api/agent/standby", struct{}{}, &resp)
	a.sb.mu.Lock()
	defer a.sb.mu.Unlock()
	if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
		a.sb.unsupport = true
		return
	}
	if err != nil {
		return
	}
	a.sb.items, a.sb.fetched = resp.Items, time.Now()
}

func (a *Agent) standbyLoop(ctx context.Context) {
	defer errreport.Recover()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.runDue(ctx, time.Now())
		}
	}
}

// due is a backup to run now, with the due time it stands for.
type due struct {
	item protocol.StandbyItem
	at   time.Time
}

// dueOffline lists the backups to run now: due at least offlineGrace ago,
// with no answer from the dashboard since. Backups due while the dashboard
// answered are its to run. Of several missed due times, only the newest runs.
func (a *Agent) dueOffline(now time.Time) []due {
	a.sb.mu.Lock()
	defer a.sb.mu.Unlock()
	if a.sb.handled == nil {
		a.sb.handled = map[string]bool{}
	}
	var out []due
	for _, it := range a.sb.items {
		var run *time.Time
		for _, t := range it.Runs {
			if t.After(now) {
				break
			}
			key := fmt.Sprintf("%d@%d", it.SourceID, t.Unix())
			if a.sb.handled[key] {
				continue
			}
			if !a.sb.contact.Before(t) {
				a.sb.handled[key] = true // the dashboard was there to run it
				continue
			}
			if now.Sub(t) < offlineGrace {
				continue
			}
			a.sb.handled[key] = true
			tt := t
			run = &tt
		}
		if run != nil {
			out = append(out, due{item: it, at: *run})
		}
	}
	return out
}

// RunDue runs the backups due at now that the dashboard couldn't; the
// standby loop calls it every 30 seconds.
func (a *Agent) RunDue(ctx context.Context, now time.Time) { a.runDue(ctx, now) }

// StandbyRuns lists the due times the agent holds for an item, for tests.
func (a *Agent) StandbyRuns(sourceID int64) []time.Time {
	a.sb.mu.Lock()
	defer a.sb.mu.Unlock()
	for _, it := range a.sb.items {
		if it.SourceID == sourceID {
			return append([]time.Time(nil), it.Runs...)
		}
	}
	return nil
}

func (a *Agent) runDue(ctx context.Context, now time.Time) {
	for _, d := range a.dueOffline(now) {
		a.runOffline(ctx, d)
	}
}

// offlineLedger keeps the signed records of a backup run on its own.
type offlineLedger struct {
	mu      sync.Mutex
	records []protocol.AttestRequest
}

func (l *offlineLedger) Append(string, string, string) (proof.LedgerEntry, error) {
	return proof.LedgerEntry{}, errors.New("offline ledger requires AppendRecord")
}

func (l *offlineLedger) AppendRecord(_ context.Context, rec *ops.Record) (proof.LedgerEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, protocol.AttestRequest{Kind: rec.Kind, SnapshotID: rec.SnapshotID, Source: rec.Source,
		Passed: rec.Passed, Envelope: rec.Envelope, Timestamp: rec.Timestamp})
	return proof.LedgerEntry{}, nil
}

func (a *Agent) runOffline(ctx context.Context, d due) {
	a.jobs.Lock()
	defer a.jobs.Unlock()
	lease := d.item.Lease
	lease.Kind = "backup"
	jl := &jobLog{a: a, offline: &offlineLedger{}}
	jl.Logf("the dashboard can't be reached and the backup of %s was due at %s: running it here", lease.Source.Name, d.at.Local().Format("15:04"))
	rep := protocol.OfflineReport{ID: randomID(), SourceID: d.item.SourceID, Due: d.at, Started: time.Now().UTC()}
	result, err := a.run(ctx, &lease, jl)
	rep.Finished, rep.OK, rep.Result = time.Now().UTC(), err == nil, result
	if err != nil {
		rep.Error = err.Error()
		jl.Logf("backup failed: %v", err)
	} else {
		jl.Logf("backup finished; it is reported when the dashboard is back")
	}
	jl.offline.mu.Lock()
	rep.Records = jl.offline.records
	jl.offline.mu.Unlock()
	jl.mu.Lock()
	rep.Log = jl.all.String()
	jl.mu.Unlock()
	if err := a.saveOffline(rep); err != nil {
		fmt.Fprintln(os.Stderr, "could not keep the report of a backup run while the dashboard was down:", err)
	}
}

func (a *Agent) offlineDir() string { return filepath.Join(a.dir, "offline") }

func (a *Agent) saveOffline(rep protocol.OfflineReport) error {
	if err := os.MkdirAll(a.offlineDir(), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(rep)
	name := filepath.Join(a.offlineDir(), rep.Started.Format("20060102T150405")+"-"+rep.ID+".json")
	tmp := name + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// sendOffline reports the backups run while the dashboard was down, oldest
// first. A report the dashboard refuses is kept aside, not resent forever.
func (a *Agent) sendOffline(ctx context.Context) {
	files, _ := filepath.Glob(filepath.Join(a.offlineDir(), "*.json"))
	sort.Strings(files)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var rep protocol.OfflineReport
		if json.Unmarshal(raw, &rep) != nil {
			_ = os.Rename(f, f+".unreadable")
			continue
		}
		code, err := a.c.post(ctx, "/api/agent/offline", rep, nil)
		switch {
		case err == nil:
			_ = os.Remove(f)
		case code == http.StatusBadRequest || code == http.StatusForbidden:
			fmt.Fprintf(os.Stderr, "the dashboard refused the report of a backup run while it was down: %v (kept in %s)\n", err, f+".refused")
			_ = os.Rename(f, f+".refused")
		default:
			return // not reachable after all: try again on the next answer
		}
	}
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
