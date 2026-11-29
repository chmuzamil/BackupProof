package proof

import "strings"

// What a restore test proved, from least to most. A level is worked out from
// the signed checks, never stored on its own, so anyone verifying a proof
// gets the same answer and older proofs have a level too.
const (
	LevelFailed      = "failed"       // the restore test did not pass
	LevelRestored    = "restored"     // the data came back from storage and matches the backup
	LevelDataChecked = "data-checked" // and the database (or a custom check) confirmed the data inside
	LevelAppVerified = "app-verified" // and the app started from the backup and served its pages
)

// LevelWords is the plain label for a level.
var LevelWords = map[string]string{
	LevelFailed:      "Failed",
	LevelRestored:    "Restore completed",
	LevelDataChecked: "Data checked",
	LevelAppVerified: "App verified",
}

// dataChecks look inside restored data rather than only at its files.
var dataChecks = []string{
	"sqlite-integrity-check", "amcheck-btree-heapallindexed", "check-table",
	"exact-row-counts", "row-count-reconciliation", "validate-collections",
	"custom-verify-command", "assert: ", "database-dump-integrity: ",
}

func isDataCheck(name string) bool {
	for _, d := range dataChecks {
		if name == d || (strings.HasSuffix(d, " ") && strings.HasPrefix(name, d)) {
			return true
		}
	}
	return false
}

// Level is what a restore test proved. The restore itself has to have passed
// and its restored content root has to match the backup's; each higher level
// needs at least one check of that kind and every such check to have passed.
func (p *DrillPredicate) Level() string {
	if !p.Passed || p.ExpectedRoot == "" || p.RestoredRoot != p.ExpectedRoot {
		return LevelFailed
	}
	restored, data, app, appFailed, appHTTP := false, false, false, false, false
	for _, c := range p.Checks {
		switch {
		case IsAppCheck(c.Name):
			app = true
			if !c.Passed {
				appFailed = true
			}
			if c.Name == "app-http-status" && c.Passed {
				appHTTP = true
			}
		case !c.Passed:
			return LevelFailed
		case c.Name == "restore-from-storage":
			restored = true
		case isDataCheck(c.Name):
			data = true
		}
	}
	switch {
	case !restored:
		return LevelFailed
	case app && !appFailed && appHTTP:
		return LevelAppVerified
	case data:
		return LevelDataChecked
	}
	return LevelRestored
}
