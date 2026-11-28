package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chmuzamil/backupproof/internal/backend"
	bpcrypto "github.com/chmuzamil/backupproof/internal/crypto"
	"github.com/chmuzamil/backupproof/internal/repo"
	"github.com/chmuzamil/backupproof/internal/snapshot"
)

// With S3 Object Lock each object is locked for N days from its upload. But
// data is shared between backups: a file stored a year ago is still part of
// today's backup, and its lock ended long ago, so whoever holds the storage
// keys could delete it and damage every backup since. Locks are therefore
// moved forward on everything still needed: the storage's settings and
// keys, every backup record and index, and the data and packs they use.
// Data nothing needs any more is left to expire, so cleanup can delete it.
//
// It's done in steps of half the lock period: each step sets every needed
// object's retention to the end of the next step plus the lock period, so
// nothing is ever locked for less than the period, and an object is touched
// once per half period.

const lockMarkerPrefix = "locks/extended-"

// lockStep returns the start of the current step and the retention date for it.
func lockStep(now time.Time, days int) (start, until time.Time) {
	step := time.Duration(max(days/2, 1)) * 24 * time.Hour
	start = now.UTC().Truncate(step)
	return start, start.Add(time.Duration(days)*24*time.Hour + step)
}

func lockedThisStep(ctx context.Context, be backend.Backend, l backend.Locker, now time.Time) bool {
	start, _ := lockStep(now, l.LockDays())
	_, err := be.Stat(ctx, lockMarkerPrefix+start.Format("20060102"))
	return err == nil
}

// KeepLocked moves Object Lock retention forward on everything the backups
// in r still need. It does nothing on storage without Object Lock, or when it
// already ran in the current step.
func KeepLocked(ctx context.Context, r *repo.Repo, log Logger) (int, error) {
	l, ok := backend.AsLocker(r.Backend())
	if !ok {
		return 0, nil
	}
	if lockedThisStep(ctx, r.Backend(), l, time.Now()) {
		return 0, nil // without reading every backup
	}
	snaps, err := snapshot.List(ctx, r)
	if err != nil {
		return 0, err
	}
	refs, errs := References(ctx, r, snaps)
	if len(errs) > 0 {
		return 0, fmt.Errorf("can't extend Object Lock: %d backup(s) unreadable: %s", len(errs), errs[0])
	}
	return extendLocks(ctx, r, refs, time.Now(), log)
}

func extendLocks(ctx context.Context, r *repo.Repo, refs map[bpcrypto.ID]struct{}, now time.Time, log Logger) (int, error) {
	if log == nil {
		log = nopLog
	}
	l, ok := backend.AsLocker(r.Backend())
	if !ok {
		return 0, nil
	}
	be := r.Backend()
	if lockedThisStep(ctx, be, l, now) {
		return 0, nil
	}
	start, until := lockStep(now, l.LockDays())
	marker := lockMarkerPrefix + start.Format("20060102")
	// The data objects still needed.
	needed := map[string]bool{}
	for id := range refs {
		needed[repo.DataKey(id)] = true
	}
	if r.Config().Version >= 2 {
		files, err := r.ReadIndexes(ctx)
		if err != nil {
			return 0, err
		}
		var zero bpcrypto.ID
		for _, f := range files {
			for _, p := range f.Packs {
				if p.ID == zero {
					continue // loose blobs: their data keys are above
				}
				for _, b := range p.Blobs {
					if _, ok := refs[b.ID]; ok {
						needed[repo.PackKey(p.ID)] = true
						break
					}
				}
			}
		}
	}
	var keys []string
	err := be.List(ctx, "", func(o backend.ObjectInfo) error {
		k := o.Key
		switch {
		case strings.HasPrefix(k, "locks/"):
		case strings.HasPrefix(k, "data/"), strings.HasPrefix(k, "packs/"):
			if needed[k] {
				keys = append(keys, k)
			}
		default:
			keys = append(keys, k)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	log("Object Lock: keeping %d objects locked until %s", len(keys), until.Format("2 Jan 2006"))
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := l.ExtendLock(ctx, k, until); err != nil {
			return 0, fmt.Errorf("extending the Object Lock of %s: %w", k, err)
		}
	}
	if err := be.Put(ctx, marker, []byte(until.Format(time.RFC3339))); err != nil {
		return len(keys), err
	}
	return len(keys), nil
}
