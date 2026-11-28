package agent

import (
	"testing"
	"time"

	"github.com/chmuzamil/backupproof/internal/protocol"
)

// Who runs a due backup: the dashboard if it answered after the due time,
// the agent once the dashboard has been silent for the grace period past it,
// and only the newest of several missed due times.
func TestDueOffline(t *testing.T) {
	base := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	item := protocol.StandbyItem{SourceID: 7, Runs: []time.Time{base, base.Add(time.Hour), base.Add(2 * time.Hour), base.Add(24 * time.Hour)}}
	newAgent := func(contact time.Time) *Agent {
		a := &Agent{}
		a.sb.items = []protocol.StandbyItem{item}
		a.sb.contact = contact
		return a
	}
	// The dashboard answered after 03:00: it ran that one.
	a := newAgent(base.Add(time.Minute))
	if got := a.dueOffline(base.Add(30 * time.Minute)); len(got) != 0 {
		t.Fatalf("ran a backup the dashboard was there for: %v", got)
	}
	// Silent since before 03:00, but within the grace period: wait.
	a = newAgent(base.Add(-time.Minute))
	if got := a.dueOffline(base.Add(5 * time.Minute)); len(got) != 0 {
		t.Fatalf("ran before the grace period ended: %v", got)
	}
	// Past it: run, once.
	if got := a.dueOffline(base.Add(11 * time.Minute)); len(got) != 1 || !got[0].at.Equal(base) {
		t.Fatalf("due: %v", got)
	}
	if got := a.dueOffline(base.Add(12 * time.Minute)); len(got) != 0 {
		t.Fatalf("ran twice: %v", got)
	}
	// Silent for three due times: only the newest runs.
	a = newAgent(base.Add(-time.Minute))
	got := a.dueOffline(base.Add(2*time.Hour + 15*time.Minute))
	if len(got) != 1 || !got[0].at.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("missed several: %v", got)
	}
	if again := a.dueOffline(base.Add(3 * time.Hour)); len(again) != 0 {
		t.Fatalf("older missed times ran later: %v", again)
	}
}
