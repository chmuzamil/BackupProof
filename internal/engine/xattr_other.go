//go:build !linux

package engine

import (
	"os"

	"github.com/chmuzamil/backupproof/internal/snapshot"
)

// Extended attributes are kept on Linux only.
func readXattrs(string) map[string][]byte { return nil }

func restoreXattrs(*os.Root, string, *snapshot.Entry, bool) {}
