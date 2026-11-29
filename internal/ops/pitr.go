package ops

import (
	"context"
	"errors"
	"fmt"

	bpcrypto "github.com/chmuzamil/backupproof/internal/crypto"
	"github.com/chmuzamil/backupproof/internal/engine"
	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/snapshot"
	"github.com/chmuzamil/backupproof/internal/source"
)

// LogSnapshotName is the name an item's change-log copies are saved under.
func LogSnapshotName(sourceName string) string { return source.LogSnapshotName(sourceName) }

// LogCaptureResult is what a change-log copy reports to the dashboard.
type LogCaptureResult struct {
	SnapshotID string          `json:"snapshotId,omitempty"` // empty when nothing changed
	Root       string          `json:"root,omitempty"`
	PITR       *source.LogMeta `json:"pitr"`
	Forgotten  int             `json:"forgotten,omitempty"`
	Stats      *snapshot.Stats `json:"stats,omitempty"`
}

// CaptureLogs copies an item's change log since start into storage as its own
// snapshot and signs it, after removing the old copies the dashboard no
// longer needs (forget). When the database wrote nothing since the last copy,
// nothing is saved and only the position and time are reported.
func CaptureLogs(ctx context.Context, e *Env, spec source.Spec, start *source.LogStart, forget []string) (*LogCaptureResult, *Record, error) {
	if spec.PITR == nil {
		return nil, nil, errors.New("point-in-time recovery is off for this item")
	}
	res := &LogCaptureResult{}
	if n, err := forgetLogs(ctx, e, spec.Name, forget); err != nil {
		e.log("warning: removing old change-log copies: %v", err)
	} else {
		res.Forgotten = n
	}
	b, err := engine.NewBuilder(ctx, e.Repo, engine.Options{Log: e.Log, Workers: e.Workers})
	if err != nil {
		return nil, nil, err
	}
	lm, extra, err := source.CaptureLogs(ctx, spec, b, start, e.Log)
	if err != nil {
		return nil, nil, err
	}
	res.PITR = lm
	if len(lm.Files) == 0 {
		return res, nil, nil
	}
	meta := extra
	meta["pitr"] = lm
	snap, err := b.Commit(ctx, &snapshot.Snapshot{
		Source: snapshot.Source{Name: LogSnapshotName(spec.Name), Kind: spec.Kind}, Tags: []string{"change-log"}, SourceMeta: meta,
	})
	if err != nil {
		return nil, nil, err
	}
	st := snap.Stats
	res.SnapshotID, res.Root, res.Stats = snap.ID.String(), snap.Root, &st
	e.log("change log %s to %s saved as %s: %d files, %d bytes uploaded", lm.StartText, lm.EndText, snap.ID.Short(), len(lm.Files), st.Uploaded)
	pred := proof.BackupPredicate{
		RepoID: e.Repo.Config().ID, SnapshotID: snap.ID.String(), Source: spec.Name, Kind: spec.Kind,
		Host: snap.Host, Time: snap.Time, Entries: snap.Entries, Bytes: st.Bytes, DurationMs: st.DurationMs,
		Storage: e.Storage, SourceMeta: publicMeta(meta), Engine: engine.Version, ChangeLog: true,
	}
	// Copies come every few minutes: they're in the ledger, but not sent to
	// public timestamp services each time.
	le := *e
	le.TSAs = nil
	rec, err := le.attest(ctx, "backup", proof.SnapshotSubject(pred.RepoID, pred.SnapshotID, snap.Root), proof.PredicateBackup, pred, pred.SnapshotID, spec.Name, true)
	return res, rec, err
}

// forgetLogs removes change-log copies of an item, refusing anything that
// isn't one.
func forgetLogs(ctx context.Context, e *Env, sourceName string, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	all, err := snapshot.List(ctx, e.Repo)
	if err != nil {
		return 0, err
	}
	mine := map[string]bool{}
	for _, s := range all {
		if s.Source.Name == LogSnapshotName(sourceName) {
			mine[s.ID.String()] = true
		}
	}
	var drop []string
	for _, id := range ids {
		if _, err := bpcrypto.ParseID(id); err != nil {
			return 0, err
		}
		if mine[id] {
			drop = append(drop, id)
		}
	}
	if len(drop) == 0 {
		return 0, nil
	}
	e.log("removing %d change-log copies older than point-in-time recovery reaches back", len(drop))
	if err := engine.Forget(ctx, e.Repo, drop); err != nil {
		return 0, fmt.Errorf("forget: %w", err)
	}
	return len(drop), nil
}
