package server

import (
	"io/fs"
	"strings"
	"unicode/utf8"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// safeStaticFS restricts the filesystem mounted at /static/ so that only regular
// files with public names are served, and turns every refusal into one 404.
//
// http.FileServerFS serves two things beyond named files: it renders a directory
// listing when the requested path is a directory (or when a directory has no
// index.html), and it serves any name the underlying filesystem contains. For
// /static/ that means a request for "/static/" lists every layer of the overlay
// filesystem, and an operator who accidentally commits "static/.env" publishes
// it. Before this rule existed the live exposure was exactly that: ".env" files,
// editor swap files, and a directory listing that named them. ".git" paths were
// already refused by the overlay filesystem (fs.ErrPermission, which answered
// 403); they are refused here too, so their existence is not observable. The
// previous release, v0.5.0, served "static/.git/…" as well, because the overlay
// refused nothing then, which is why that rule is not redundant.
//
// Three rules are applied here, and this type is where a request meets them:
//
//   - the requested-name rule: no path element may begin with "." ("." and ".."
//     included). isPublicStaticPath implements it here, with no exception, not
//     even for .well-known. The PublicSub("static") view refuses a hidden name that
//     resolves to itself, but not a hidden link to a public file, so this rule is
//     not redundant.
//   - the regular-file rule: only a regular file is served. A directory answers
//     404, so it can never be listed. A named pipe, a socket and a device are
//     refused one layer down, by the PublicSub view, before it opens them: opening
//     a pipe blocks until a writer appears, and this wrapper cannot tell before the
//     open.
//   - the HTTP mapping: what the filesystem refuses is 404, what the server is
//     not allowed to read is 403, and a real I/O fault stays 500. isRefusal in
//     internal/overlayfs decides which is which, and this file applies it.
//
// The resolved-path rule — a symlink whose target resolves through a
// dot-prefixed element — lives in internal/overlayfs.PublicSub, the view main.go
// mounts here, together with the refusal of special files and the distinction
// between a host permission error and a refusal. Its layer decides that rule
// before the file is opened, so the path that is checked is the path that is
// served. Two homes, on purpose: the name of a request and the target of a link
// are different questions.
type safeStaticFS struct {
	fsys fs.FS
}

// newSafeStaticFS wraps fsys so it is safe to mount under /static/. fsys is the
// PublicSub view of the static directory (see cmd/blogflow), so the
// resolved-path rule has already been applied when Open returns a file.
func newSafeStaticFS(fsys fs.FS) fs.FS {
	return safeStaticFS{fsys: fsys}
}

// Open opens name when it is a public, regular, readable path and reports
// fs.ErrNotExist otherwise. A refusal is the same 404 a missing file gets, so a
// refused path normally looks like a missing one; the design doc's limits
// (overlay-filesystem.md, "Static mount guarantee") say where that stops: a link
// to a missing target inside its layer falls through to the next layer, so the
// answer can still show whether the target exists.
func (s safeStaticFS) Open(name string) (fs.File, error) {
	if !isPublicStaticPath(name) || !isServableStaticName(name) {
		return nil, notExistError("open", name)
	}

	f, err := s.fsys.Open(name)
	if err != nil {
		if overlayfs.IsRefusal(err) {
			return nil, notExistError("open", name)
		}
		// A file the server may not read (403) and a real I/O fault (500) are
		// the host's to report; neither proves anything about the name.
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, notExistError("open", name)
	}

	return f, nil
}

// isPublicStaticPath reports whether name is a slash-separated path in which no
// element starts with a dot. Empty elements (a leading, trailing, or doubled
// separator) are tolerated here; the underlying fs.FS validates the path and
// http.FileServerFS cleans it before opening.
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

// isServableStaticName reports whether name can be handed to a filesystem at all.
// A NUL byte or invalid UTF-8 is a malformed request rather than a missing file,
// so it gets the same 404 as a refused one instead of the 500 the operating
// system would produce.
func isServableStaticName(name string) bool {
	return utf8.ValidString(name) && !strings.ContainsRune(name, 0)
}

// notExistError builds the *fs.PathError http.FileServerFS maps to a 404.
func notExistError(op, name string) error {
	return &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
}
