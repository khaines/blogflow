package overlayfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// IsRefusal reports whether err is a refusal or a malformed path rather than a
// host fault: the filesystem will not publish this name, so the caller's answer
// is "there is nothing here". The /static/ mount turns every refusal into 404
// (see internal/server/static.go), and the static homepage logs one as refused
// rather than missing.
//
// The errno is checked first because syscall.EACCES and syscall.EPERM both
// satisfy errors.Is(err, fs.ErrPermission); telling a refusal apart from an
// unreadable file needs the errno itself. EACCES and EPERM are not refusals: the
// file is there and the server may not read it. EIO and other errno values are
// faults too. ENOTDIR, ENAMETOOLONG and ELOOP are refusals: a path below a file,
// a name too long to exist, and a link that loops are answers, not faults.
func IsRefusal(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.ENOTDIR || errno == syscall.ENAMETOOLONG || errno == syscall.ELOOP
	}
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrInvalid)
}

// isHostPermissionErr reports whether err is the operating system's own
// permission failure (EACCES or EPERM). It is deliberately not
// errors.Is(err, fs.ErrPermission): that also matches the overlay's refusals,
// which carry no errno, and syscall.EACCES satisfies it too.
func isHostPermissionErr(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == syscall.EACCES || errno == syscall.EPERM)
}

// blockedByHost reports whether walking name inside the layer rooted at root
// stops on a directory the process may not enter, with no link on the way. That
// is the only case where a permission error is the host's to report rather than a
// refusal: the request names no link, so the answer says nothing about a target.
// A walk that finishes without a link is not this case either, and neither is a
// walk that hits a link first.
func blockedByHost(root, name string) bool {
	p := root
	if p == "" {
		return false
	}
	for _, elem := range strings.Split(name, "/") {
		p = filepath.Join(p, elem)
		info, err := os.Lstat(p)
		if err != nil {
			var errno syscall.Errno
			if errors.As(err, &errno) && (errno == syscall.EACCES || errno == syscall.EPERM) {
				return true
			}
			return false
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return false // a link came first: the path is about a target
		}
	}
	return false
}
