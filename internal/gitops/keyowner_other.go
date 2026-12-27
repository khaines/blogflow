//go:build !unix

package gitops

import "io/fs"

// fileOwner reports that the owner of a file is unknown here, so checkKeyMode
// allows no group access.
func fileOwner(fs.FileInfo) (int, bool) { return 0, false }
