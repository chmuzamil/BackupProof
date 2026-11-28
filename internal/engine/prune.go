package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/chmuzamil/backupproof/internal/repo"
	"github.com/chmuzamil/backupproof/internal/snapshot"
)

type PruneOptions struct {
	// Grace protects recently written blobs that may belong to a backup that
	// is still running. Without repository locks this is what makes prune
	// safe to run concurrently with backups.
	Grace time.Duration
	// MarkAge is how long an unused blob stays marked before it is deleted.
	// Backups that start after the mark upload the data again instead of
	// reusing it, so only a backup already running for this long is at risk.
	// Negative deletes without waiting.
	MarkAge time.Duration
	DryRun  bool
	Log     Logger
}

type PruneResult struct {
	Deleted      int   `json:"deleted"`
	DeletedBytes int64 `json:"deletedBytes"`
	KeptRecent   int   `json:"keptRecent"`
	Marked       int   `json:"marked"`
	Locked       int   `json:"locked"`
	// Repacked and IndexFiles are for v2 storage: packs rewritten with only
	// what is still needed, and index files folded into one.
	Repacked   int `json:"repacked,omitempty"`
	IndexFiles int `json:"indexFiles,omitempty"`
}

// Forget removes snapshot records. Data is reclaimed by Prune.
func Forget(ctx context.Context, r *repo.Repo, ids []string) error {
	for _, id := range ids {
		if err := r.Backend().Delete(ctx, "snapshots/"+id); err != nil {
			return fmt.Errorf("forget %s: %w", id[:8], err)
		}
	}
	return nil
}

// Prune deletes blobs no longer referenced by any snapshot.
func Prune(ctx context.Context, r *repo.Repo, opts PruneOptions) (PruneResult, error) {
	if opts.Log == nil {
		opts.Log = nopLog
	}
	if opts.Grace == 0 {
		opts.Grace = 6 * time.Hour
	}
	if opts.MarkAge == 0 {
		opts.MarkAge = 24 * time.Hour
	}
	var res PruneResult
	snaps, err := snapshot.List(ctx, r)
	if err != nil {
		return res, err
	}
	refs, errs := References(ctx, r, snaps)
	if len(errs) > 0 {
		// Never delete data when we cannot see every reference.
		return res, fmt.Errorf("refusing to prune: %d snapshot(s) unreadable: %s", len(errs), errs[0])
	}
	if !opts.DryRun {
		if _, err := extendLocks(ctx, r, refs, time.Now(), opts.Log); err != nil {
			return res, err
		}
	}
	if r.Config().Version >= 2 {
		return pruneV2(ctx, r, opts, refs)
	}
	stored, err := storedBlobs(ctx, r)
	if err != nil {
		return res, err
	}
	marks, err := r.PruneMarks(ctx)
	if err != nil {
		return res, err
	}
	now := time.Now()
	nextMarks := map[string]int64{}
	cutoff := now.Add(-opts.Grace)
	for id, info := range stored {
		if _, ok := refs[id]; ok {
			continue
		}
		if info.Modified.After(cutoff) {
			res.KeptRecent++
			continue
		}
		key := id.String()
		marked, ok := marks[key]
		if !ok {
			marked = now.Unix()
		}
		if opts.MarkAge > 0 && now.Sub(time.Unix(marked, 0)) < opts.MarkAge {
			nextMarks[key] = marked
			res.Marked++
			continue
		}
		if opts.DryRun {
			res.Deleted++
			res.DeletedBytes += info.Size
			continue
		}
		if err := r.Backend().Delete(ctx, repo.DataKey(id)); err != nil {
			// Object-locked blobs cannot be deleted until retention expires.
			res.Locked++
			nextMarks[key] = marked
			continue
		}
		res.Deleted++
		res.DeletedBytes += info.Size
	}
	if !opts.DryRun && (len(marks) > 0 || len(nextMarks) > 0) {
		if err := r.SavePruneMarks(ctx, nextMarks); err != nil {
			return res, err
		}
	}
	opts.Log("prune: deleted %d blobs (%d bytes), %d waiting to be deleted, %d too recent, %d locked", res.Deleted, res.DeletedBytes, res.Marked, res.KeptRecent, res.Locked)
	return res, nil
}
