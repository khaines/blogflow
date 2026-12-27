//go:build unix

package gitops

import (
	"io/fs"
	"syscall"
)

// fileOwner returns the ID of the user that owns the file that info describes.
// It reports false if info does not say.
func fileOwner(info fs.FileInfo) (int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}
