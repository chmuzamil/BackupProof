package engine

import (
	"io/fs"
	"strings"

	"github.com/chmuzamil/backupproof/internal/snapshot"
)

// File details beyond content, owner and permissions: the setuid, setgid and
// sticky bits, the owner's and group's names, and extended attributes (which
// hold ACLs and file capabilities on Linux). None of them is part of the
// content root, so older versions read these backups as before and ignore them.

// unixMode is a file mode in the Unix encoding: permissions plus 04000
// (setuid), 02000 (setgid) and 01000 (sticky).
func unixMode(m fs.FileMode) uint32 {
	v := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		v |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		v |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		v |= 0o1000
	}
	return v
}

// goMode turns a recorded mode back into Go's. The setuid and setgid bits
// are only put back when the file's original owner is too: restored into a
// folder by root, a program that was setuid to its user would otherwise
// become setuid root.
func goMode(v uint32, withOwner bool) fs.FileMode {
	m := fs.FileMode(v & 0o777)
	if v&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	if withOwner {
		if v&0o4000 != 0 {
			m |= fs.ModeSetuid
		}
		if v&0o2000 != 0 {
			m |= fs.ModeSetgid
		}
	}
	return m
}

// entryMeta records a file's details for the backup. Owner names aren't kept
// for Docker volumes: their numbers belong to the container's users, which
// the server may name differently or not at all.
func (b *Builder) entryMeta(e *snapshot.Entry, osPath string, info fs.FileInfo) {
	e.UID, e.GID = entryOwner(info)
	if e.Type == snapshot.TypeSymlink {
		e.Mode = 0
	} else {
		e.Mode = unixMode(info.Mode())
		e.Xattrs = readXattrs(osPath)
	}
	if !strings.HasPrefix(e.Path, "docker/") {
		e.User, e.Group = ownerNames(e.UID, e.GID)
	}
}
