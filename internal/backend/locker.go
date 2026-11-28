package backend

import (
	"context"
	"time"
)

// Locker is storage with S3 Object Lock: objects can't be deleted or changed
// until their retention date. Retention is only ever pushed later.
type Locker interface {
	// LockDays is how long each object stays locked.
	LockDays() int
	// ExtendLock moves an object's retention date to until.
	ExtendLock(ctx context.Context, key string, until time.Time) error
}

// AsLocker returns b as a Locker when it applies Object Lock, looking
// through wrappers such as Throttle.
func AsLocker(b Backend) (Locker, bool) {
	for {
		if l, ok := b.(Locker); ok && l.LockDays() > 0 {
			return l, true
		}
		u, ok := b.(interface{ Unwrap() Backend })
		if !ok {
			return nil, false
		}
		b = u.Unwrap()
	}
}

// Unwrap returns the storage a throttle wraps.
func (t *throttled) Unwrap() Backend { return t.Backend }
