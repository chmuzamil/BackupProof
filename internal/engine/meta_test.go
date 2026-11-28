package engine

import (
	"io/fs"
	"testing"
)

func TestModeBits(t *testing.T) {
	for _, m := range []fs.FileMode{0o755, 0o644 | fs.ModeSetuid, 0o2775 & 0o777 | fs.ModeSetgid, 0o777 | fs.ModeSticky, 0o4755&0o777 | fs.ModeSetuid | fs.ModeSetgid} {
		if got := goMode(unixMode(m), true); got != m {
			t.Errorf("%v → %o → %v", m, unixMode(m), got)
		}
	}
	if got := unixMode(0o755 | fs.ModeSetuid | fs.ModeSticky); got != 0o5755 {
		t.Errorf("unix mode %o, want 5755", got)
	}
	// Without the owner, setuid and setgid are dropped; sticky is harmless.
	if got := goMode(0o7755, false); got != 0o755|fs.ModeSticky {
		t.Errorf("without owner: %v", got)
	}
}
