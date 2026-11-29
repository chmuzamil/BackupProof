// Package drill performs restore drills: it restores a snapshot from storage
// into an empty directory (never from a local cache), proves the restored
// bytes reproduce the snapshot's Merkle root, then starts the data in an
// isolated sandbox and runs engine-native integrity checks, row-count
// reconciliation against the source, and user assertions.
package drill

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chmuzamil/backupproof/internal/engine"
	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/repo"
	"github.com/chmuzamil/backupproof/internal/snapshot"
	"github.com/chmuzamil/backupproof/internal/source"
)

type Options struct {
	WorkDir string // parent for the temporary restore dir
	Log     engine.Logger
	// Keep leaves the restored files in place for inspection.
	Keep bool
	// Logs are change-log copies to replay on a database backup, oldest
	// first, and Target the moment to stop at (zero: the end of them).
	Logs   []source.LogRef
	Target time.Time
}

type Result struct {
	StartedAt     time.Time
	FinishedAt    time.Time
	RestoredRoot  string
	RestoredBytes int64
	Sandbox       string
	Checks        []proof.Check
	Passed        bool
	RestoreDir    string
	// StorageUnreadable: the restore stopped only because storage wouldn't
	// hand some data over, even after retrying; nothing was found damaged.
	StorageUnreadable bool
	// Duration is measured on the monotonic clock (wall-clock timestamps
	// can be too coarse for fast restores).
	Duration time.Duration
}

type runner struct {
	res *Result
	log engine.Logger
	// For point-in-time recovery: the storage, the change log to replay and
	// where to put it, and what to remove when done.
	rp      *repo.Repo
	logs    []source.LogRef
	target  time.Time
	work    string
	cleanup []func()
}

func (r *runner) done() {
	for _, f := range r.cleanup {
		f()
	}
}

func (r *runner) check(name string, fn func() (string, error)) bool {
	start := time.Now()
	detail, err := fn()
	c := proof.Check{Name: name, Passed: err == nil, Detail: detail, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		c.Detail = err.Error()
		if detail != "" {
			c.Detail = detail + ": " + err.Error()
		}
	}
	r.res.Checks = append(r.res.Checks, c)
	status := "PASS"
	if !c.Passed {
		status = "FAIL"
	}
	r.log("[%s] %s — %s", status, name, c.Detail)
	return c.Passed
}

// Run executes a full restore drill for one snapshot.
func Run(ctx context.Context, rp *repo.Repo, s snapshot.WithID, spec source.Spec, opts Options) (*Result, error) {
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	began := time.Now()
	res := &Result{StartedAt: began.UTC(), Sandbox: "host-filesystem"}
	r := &runner{res: res, log: opts.Log, rp: rp, logs: opts.Logs, target: opts.Target, work: opts.WorkDir}
	defer r.done()

	dir, err := os.MkdirTemp(opts.WorkDir, "bp-drill-*")
	if err != nil {
		return nil, err
	}
	res.RestoreDir = dir
	if !opts.Keep {
		defer RemoveLeftover(dir)
	}

	// A restore that can't fit would fail partway and look like a bad backup,
	// so check the space first and say plainly when it's the server.
	need := uint64(max(s.Stats.Bytes, 0)) + drillDiskReserve
	if free, ok := drillFreeBytes(dir); ok {
		if !r.check("disk-space", func() (string, error) {
			if free < need {
				return "", fmt.Errorf("the restore needs about %s free on this server and %s is free: a limit of this server, %s. Free some space or run restore tests on another server", humanBytes(need), humanBytes(free), NotTheBackup)
			}
			return fmt.Sprintf("%s free, about %s needed", humanBytes(free), humanBytes(need)), nil
		}) {
			res.Duration = time.Since(began)
			res.FinishedAt = res.StartedAt.Add(res.Duration)
			return res, nil
		}
	}

	restored := r.check("restore-from-storage", func() (string, error) {
		rr, err := engine.Restore(ctx, rp, s.Snapshot, dir, engine.RestoreOptions{Owners: spec.Drill.AppTest != nil, Log: opts.Log})
		res.RestoredBytes = rr.Bytes
		res.StorageUnreadable = errors.Is(err, engine.ErrUnreadable)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%d files, %d bytes, every chunk authenticated and every file hash verified", rr.Files, rr.Bytes), nil
	})
	if restored {
		r.check("content-root", func() (string, error) {
			root, n, err := engine.TreeRoot(dir)
			res.RestoredRoot = root
			if err != nil {
				return "", err
			}
			if root != s.Root {
				return "", fmt.Errorf("restored tree root %s… does not match snapshot root %s…", root[:16], s.Root[:16])
			}
			return fmt.Sprintf("Merkle root of %d restored entries matches the snapshot (%s…)", n, root[:16]), nil
		})
		switch spec.Kind {
		case "files", "command", "import", "docker", "system":
			filesChecks(ctx, r, dir, spec)
			dumpChecks(ctx, r, dir, spec)
		case "sqlite":
			sqliteChecks(ctx, r, dir, s, spec)
		case "postgres":
			postgresChecks(ctx, r, dir, s, spec)
		case "mysql":
			mysqlChecks(ctx, r, dir, s, spec)
		case "mongodb":
			mongoChecks(ctx, r, dir, s, spec)
		}
		if spec.Drill.Command != "" {
			r.check("custom-verify-command", func() (string, error) {
				out, err := source.Shell(ctx, spec.Drill.Command, map[string]string{"RESTORE_DIR": dir})
				return strings.TrimSpace(lastLine(out)), err
			})
		}
	}
	// The restore time stops here: waiting for an app to start isn't part of it.
	res.Duration = time.Since(began)
	res.FinishedAt = res.StartedAt.Add(res.Duration)
	if spec.Drill.AppTest != nil && allPassed(res.Checks) {
		appChecks(ctx, r, dir, spec, opts.WorkDir)
	}
	res.Passed = allPassed(dataChecks(res.Checks))
	return res, nil
}

func dataChecks(checks []proof.Check) []proof.Check {
	var out []proof.Check
	for _, c := range checks {
		if !proof.IsAppCheck(c.Name) {
			out = append(out, c)
		}
	}
	return out
}

func allPassed(checks []proof.Check) bool {
	for _, c := range checks {
		if !c.Passed {
			return false
		}
	}
	return len(checks) > 0
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func filesChecks(_ context.Context, r *runner, dir string, spec source.Spec) {
	if len(spec.Drill.ExpectPaths) > 0 {
		r.check("expected-paths", func() (string, error) {
			var missing []string
			for _, p := range spec.Drill.ExpectPaths {
				if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(snapshot.CleanPath(p)))); err != nil {
					missing = append(missing, p)
				}
			}
			if len(missing) > 0 {
				return "", fmt.Errorf("missing after restore: %s", strings.Join(missing, ", "))
			}
			return fmt.Sprintf("all %d expected paths present", len(spec.Drill.ExpectPaths)), nil
		})
	}
	if spec.Drill.MinFiles > 0 {
		r.check("minimum-file-count", func() (string, error) {
			n := 0
			// The callback never returns an error (unreadable entries are skipped), so neither does WalkDir.
			_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					n++
				}
				return nil
			})
			if n < spec.Drill.MinFiles {
				return "", fmt.Errorf("restored %d files, expected at least %d", n, spec.Drill.MinFiles)
			}
			return fmt.Sprintf("%d files restored (minimum %d)", n, spec.Drill.MinFiles), nil
		})
	}
}

// metaCounts reads the per-table counts captured at backup time.
func metaCounts(s snapshot.WithID) (map[string]int64, bool) {
	out := map[string]int64{}
	raw, ok := s.SourceMeta["tables"].(map[string]any)
	if !ok {
		return out, false
	}
	for k, v := range raw {
		if f, ok := v.(float64); ok {
			out[k] = int64(f)
		}
	}
	exact, _ := s.SourceMeta["countsExact"].(bool)
	return out, exact
}

// Reconcile compares counts captured at backup time with exact counts after
// restore. Exact sources must match exactly. Estimates (pg_stat, InnoDB) only
// fail when the restore has materially fewer rows than expected.
func Reconcile(expected map[string]int64, exact bool, restored map[string]int64, tolerance float64) (string, error) {
	if tolerance <= 0 {
		tolerance = 0.2
	}
	var problems []string
	names := make([]string, 0, len(expected))
	for t := range expected {
		names = append(names, t)
	}
	sort.Strings(names)
	var total int64
	for _, t := range names {
		want := expected[t]
		got, ok := restored[t]
		if !ok {
			problems = append(problems, t+": table missing after restore")
			continue
		}
		total += got
		if exact {
			if got != want {
				problems = append(problems, fmt.Sprintf("%s: %d rows restored, %d at backup", t, got, want))
			}
			continue
		}
		if want >= 100 && float64(got) < float64(want)*(1-tolerance) {
			problems = append(problems, fmt.Sprintf("%s: %d rows restored, ~%d estimated at backup (-%.0f%%)", t, got, want, 100*(1-float64(got)/float64(want))))
		}
	}
	if len(problems) > 0 {
		return "", fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	kind := "exact"
	if !exact {
		kind = fmt.Sprintf("estimate within %.0f%%", tolerance*100)
	}
	return fmt.Sprintf("%d tables, %d rows reconciled with backup-time counts (%s)", len(names), total, kind), nil
}

func truthy(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "", "0", "f", "false", "null", "no":
		return false
	}
	if f, err := parseFloat(v); err == nil {
		return f != 0 && !math.IsNaN(f)
	}
	return true
}

func parseFloat(s string) (float64, error) {
	var f float64
	_, err := fmt.Sscanf(s, "%g", &f)
	return f, err
}

func findStream(dir, prefix string) (string, error) {
	var found string
	// The callback never returns an error (unreadable entries are skipped), so neither does WalkDir.
	_ = filepath.WalkDir(filepath.Join(dir, prefix), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && found == "" && !strings.HasSuffix(p, "globals.sql") {
			found = p
		}
		return nil
	})
	if found == "" {
		return "", fmt.Errorf("no %s dump in snapshot", prefix)
	}
	return found, nil
}

// NotTheBackup ends the detail of a check that failed because the server
// running the restore test ran out of memory or disk. The dashboard looks for
// it to tell the owner nothing was found wrong with the backup.
const NotTheBackup = "not a fault in the backup"

// LimitOnlyFailure reports a restore test whose every failed check failed for
// lack of memory or disk on the server running it.
func LimitOnlyFailure(checks []proof.Check) bool {
	failed := false
	for _, c := range checks {
		if c.Passed {
			continue
		}
		if !strings.Contains(c.Detail, NotTheBackup) {
			return false
		}
		failed = true
	}
	return failed
}

// drillDiskReserve is the free space a restore test leaves on top of the
// restored data, for the database's own files and the server itself.
const drillDiskReserve = uint64(1 << 30)

// drillFreeBytes is replaced by the tests.
var drillFreeBytes = freeBytes

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
