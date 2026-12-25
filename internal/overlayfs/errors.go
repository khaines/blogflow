package overlayfs

import (
	"errors"
	"io/fs"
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

// errTargetRefused is returned by RelinkLayer when the link on a layer's
// configured path now leads to a directory it may not follow. The text is a
// fixed reason: a caller logs it to an operator and it names no path.
var errTargetRefused = errors.New("link does not lead to a git-sync checkout in the same place as at startup")

// errRelinkRace is returned by RelinkLayer when the layer is no longer the value
// the relink started from.
var errRelinkRace = errors.New("the content layer changed at the same time")

// errLinkChanged is the reason a relink reports when the configured path does not
// lead to the directory it resolved to.
var errLinkChanged = errors.New("link changed while it was being read")

// errNotDirectory is the reason a relink reports when the configured path leads to
// something that is not a directory.
var errNotDirectory = errors.New("not a directory")
