package server

import (
	"io/fs"
	"strings"
)

// safeStaticFS restricts the filesystem handed to http.FileServerFS so that
// /static/ can only ever serve regular files with public names.
//
// http.FileServerFS serves two things beyond named files: it renders a
// directory listing when the requested path is a directory (or when a
// directory has no index.html), and it happily serves any name the underlying
// filesystem contains. For /static/ that means a request for "/static/"
// lists every layer of the overlay filesystem, and an operator who
// accidentally commits "static/.env" or "static/.git/config" publishes it.
//
// safeStaticFS closes both holes at the single point where static assets are
// mounted:
//
//   - directories report fs.ErrNotExist, so they 404 instead of listing;
//   - any path element beginning with "." ("." / ".." included) reports
//     fs.ErrNotExist, so dotfiles and VCS metadata are unreachable.
//
// Path traversal out of the static root is already rejected by
// http.FileServerFS and by the overlay filesystem; the dot rule here is an
// additional independent layer rather than a replacement.
//
// fs.ErrNotExist is deliberate: a 404 keeps the existence of these paths
// unobservable, whereas 403 would confirm that a file such as "static/.env"
// is present. No feature in this repo serves /.well-known/ from /static/, so
// there is no dot-prefixed exception.
type safeStaticFS struct {
	fsys fs.FS
}

// newSafeStaticFS wraps fsys so it is safe to mount under /static/.
func newSafeStaticFS(fsys fs.FS) fs.FS {
	return safeStaticFS{fsys: fsys}
}

// Open opens name when it is a public, non-directory path and reports
// fs.ErrNotExist otherwise.
func (s safeStaticFS) Open(name string) (fs.File, error) {
	if !isPublicStaticPath(name) {
		return nil, notExistError("open", name)
	}

	f, err := s.fsys.Open(name)
	if err != nil {
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, notExistError("open", name)
	}

	return f, nil
}

// isPublicStaticPath reports whether name is a slash-separated path in which
// no element starts with a dot. Empty elements (a leading, trailing, or
// doubled separator) are tolerated here; the underlying fs.FS validates the
// path and http.FileServerFS cleans it before opening.
func isPublicStaticPath(name string) bool {
	if name == "" {
		return false
	}
	for _, elem := range strings.Split(name, "/") {
		if strings.HasPrefix(elem, ".") {
			return false
		}
	}
	return true
}

// notExistError builds the *fs.PathError http.FileServerFS maps to a 404.
func notExistError(op, name string) error {
	return &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
}
