package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chmuzamil/backupproof/internal/backend"
	"github.com/chmuzamil/backupproof/internal/repo"
	"github.com/chmuzamil/backupproof/internal/snapshot"
)

// lockingStore is a folder that pretends to have Object Lock and records
// each retention it is asked to set.
type lockingStore struct {
	backend.Backend
	mu    sync.Mutex
	until map[string]time.Time
}

func (l *lockingStore) LockDays() int { return 30 }

func (l *lockingStore) ExtendLock(_ context.Context, key string, until time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.until[key] = until
	return nil
}

// Object Lock is kept ahead on everything a backup needs, including data
// stored long ago, and not on data nothing needs any more.
func TestObjectLockKeptAhead(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(map[int]string{1: "v1", 2: "v2"}[version], func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			local, _ := backend.NewLocal(filepath.Join(dir, "repo"))
			store := &lockingStore{Backend: local, until: map[string]time.Time{}}
			// Through a throttle, as the agent opens storage.
			r, err := repo.InitVersion(ctx, backend.Throttle(store, 0, 0), []byte("correct horse battery"), testParams, version)
			if err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(dir, "src")
			writeTree(t, src)
			first := backup(t, r, src, nil)
			// The second backup only has different data: what the first one
			// stored alone becomes unneeded once it's forgotten.
			if err := os.RemoveAll(filepath.Join(src, "sub")); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(src, "new.txt"), []byte("new data"), 0o644)
			backup(t, r, src, &first)
			if err := Forget(ctx, r, []string{first.ID.String()}); err != nil {
				t.Fatal(err)
			}

			n, err := KeepLocked(ctx, r, t.Logf)
			if err != nil || n == 0 {
				t.Fatalf("KeepLocked: %d, %v", n, err)
			}
			_, until := lockStep(time.Now(), 30)
			if until.Before(time.Now().Add(30 * 24 * time.Hour)) {
				t.Fatalf("locked until %v, less than the lock period from now", until)
			}
			var data, meta int
			for k, u := range store.until {
				if !u.Equal(until) {
					t.Errorf("%s locked until %v, want %v", k, u, until)
				}
				if strings.HasPrefix(k, "data/") || strings.HasPrefix(k, "packs/") {
					data++
				} else {
					meta++
				}
			}
			if data == 0 || meta == 0 || store.until["config"].IsZero() {
				t.Fatalf("extended %d data and %d other objects: %v", data, meta, keysOf(store.until))
			}
			// Data the forgotten backup had alone isn't kept locked.
			snaps, _ := snapshot.List(ctx, r)
			refs, _ := References(ctx, r, snaps)
			stored := 0
			_ = local.List(ctx, "", func(o backend.ObjectInfo) error {
				if strings.HasPrefix(o.Key, "data/") || strings.HasPrefix(o.Key, "packs/") {
					stored++
				}
				return nil
			})
			if version == 1 && data >= stored {
				t.Errorf("all %d data objects were kept locked, including unneeded ones (%d needed)", stored, len(refs))
			}
			// Once per step.
			if n, err := KeepLocked(ctx, r, t.Logf); err != nil || n != 0 {
				t.Fatalf("second run in the same step: %d, %v", n, err)
			}
		})
	}
}

func keysOf(m map[string]time.Time) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestLockStep(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for h := 0; h < 24*40; h += 7 {
		now := base.Add(time.Duration(h) * time.Hour)
		_, until := lockStep(now, 30)
		if left := until.Sub(now); left < 30*24*time.Hour || left > 45*24*time.Hour {
			t.Fatalf("at %v: locked for %v more", now, left)
		}
	}
}
