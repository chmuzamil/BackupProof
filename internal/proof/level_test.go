package proof

import "testing"

func TestDrillLevel(t *testing.T) {
	pass := func(n string) Check { return Check{Name: n, Passed: true} }
	fail := func(n string) Check { return Check{Name: n} }
	restored := []Check{pass("restore-from-storage"), pass("content-root")}
	cases := []struct {
		name   string
		passed bool
		root   string
		checks []Check
		want   string
	}{
		{"files only", true, "r", append(restored, pass("expected-paths")), LevelRestored},
		{"database checked", true, "r", append(restored, pass("pg_restore"), pass("amcheck-btree-heapallindexed")), LevelDataChecked},
		{"an assertion", true, "r", append(restored, pass("assert: users exist")), LevelDataChecked},
		{"a loaded dump alone isn't checked", true, "r", append(restored, pass("database-dump: shop")), LevelRestored},
		{"app verified", true, "r", append(restored, pass("exact-row-counts"), pass("app-running"), pass("app-http-status")), LevelAppVerified},
		{"app failed", true, "r", append(restored, pass("exact-row-counts"), pass("app-running"), fail("app-http-status")), LevelDataChecked},
		{"app without a page check", true, "r", append(restored, pass("app-running")), LevelRestored},
		{"test failed", false, "r", append(restored, fail("exact-row-counts")), LevelFailed},
		{"root mismatch", true, "other", restored, LevelFailed},
		{"no restore check", true, "r", []Check{pass("content-root")}, LevelFailed},
	}
	for _, c := range cases {
		p := DrillPredicate{Passed: c.passed, ExpectedRoot: "r", RestoredRoot: c.root, Checks: c.checks}
		if got := p.Level(); got != c.want {
			t.Errorf("%s: level %q, want %q", c.name, got, c.want)
		}
	}
}
