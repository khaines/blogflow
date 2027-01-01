package server

import (
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// safeStaticFS restricts the filesystem mounted at /static/ so that only regular
// files with public names that are not backup names are served, and turns every
// refusal into one 404.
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
// Four rules are applied here, and this type is where a request meets them:
//
//   - the requested-name rule: no path element may begin with "." ("." and ".."
//     included). isPublicStaticPath implements it here, with no exception, not
//     even for .well-known. The PublicSub("static") view refuses a hidden name that
//     resolves to itself, but not a hidden link to a public file, so this rule is
//     not redundant.
//   - the backup-name rule: a file that isBackupName reports answers 404. It is
//     a safety net against a file added by accident, not access control.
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
	if !isPublicStaticPath(name) || !isServableStaticName(name) || isBackupName(name) {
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

// newStaticHandler serves fsys through safeStaticFS, with an ETag for every
// file: a built-in file's tag is a hash of its content, kept for the process
// lifetime, and a file on disk gets a tag of its content too, computed again
// when the file's modification time or size changes (#495).
func newStaticHandler(fsys fs.FS) http.Handler {
	safe := newSafeStaticFS(fsys)
	tags := &sync.Map{} // name -> ETag of an embedded file
	disk := &sync.Map{} // name -> diskTag of a file on disk
	// Both maps are keyed by name and never evicted: they hold at most one
	// entry per distinct static name ever requested.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// net/http consults If-Modified-Since only when If-None-Match is absent,
		// and the date rule answers 304 for a file that is not newer, which is
		// wrong now that the content decides the tag: a client that never stored
		// an ETag would keep a copy it should not. Such a request is answered
		// with the file itself, which carries the ETag, so the client asks by
		// ETag thereafter (#495). If-None-Match is never touched.
		if r.Header.Get("If-None-Match") == "" {
			r.Header.Del("If-Modified-Since")
		}
		http.FileServerFS(etagFS{fsys: safe, tags: tags, disk: disk, header: w.Header()}).ServeHTTP(w, r)
	})
}

// etagFS serves one request: Open sets the ETag header from the very file that
// it returns, so a reload cannot put another file's bytes under it.
type etagFS struct {
	fsys   fs.FS
	tags   *sync.Map
	disk   *sync.Map
	header http.Header
}

// diskTag is the cached ETag of a file on disk, with the modification time and
// the size it was computed from: a file whose time or size changed is hashed
// again. The time is the full modification time Stat reports, not the second
// the Last-Modified header shows (#495).
type diskTag struct {
	etag    string
	modtime time.Time
	size    int64
}

// Open sets ETag for every file it serves. A file on disk has a Sys value, an
// embedded one has none. The two caches are separate, so a name that moves
// between a directory and the embedded defaults can never inherit the other
// kind's tag.
func (e etagFS) Open(name string) (fs.File, error) {
	f, err := e.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.Sys() != nil {
		tag, err := e.diskTag(name, info, f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		e.header.Set("ETag", tag)
		return f, nil
	}
	// Tags of embedded files are kept by name, so a layer without Sys must
	// never change while the process runs.
	tag, ok := e.tags.Load(name)
	if !ok {
		sum := sha256.New()
		_, err := io.Copy(sum, f)
		if err == nil {
			_, err = f.(io.Seeker).Seek(0, io.SeekStart)
		}
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		tag = fmt.Sprintf(`"%x"`, sum.Sum(nil)[:16])
		e.tags.Store(name, tag)
	}
	e.header.Set("ETag", tag.(string))
	return f, nil
}

// diskTag returns the cached ETag of a file on disk. The cache entry is reused
// only while the modification time and the size are the ones the tag was
// computed from; anything else hashes the file again. A replacement with the
// same modification time AND the same size keeps the cached tag: the one shape
// #495 leaves to the operator.
func (e etagFS) diskTag(name string, info fs.FileInfo, f fs.File) (string, error) {
	modtime, size := info.ModTime(), info.Size()
	if cached, ok := e.disk.Load(name); ok {
		if dt := cached.(diskTag); dt.modtime.Equal(modtime) && dt.size == size {
			return dt.etag, nil
		}
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	// ServeContent reads the file from the start: put it back.
	seeker, ok := f.(io.Seeker)
	if !ok {
		return "", fmt.Errorf("static: %s: file is not seekable", name)
	}
	if _, err := seeker.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	tag := fmt.Sprintf(`"%x"`, sum.Sum(nil)[:16])
	e.disk.Store(name, diskTag{etag: tag, modtime: modtime, size: size})
	return tag, nil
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

// isBackupName reports whether the last element of name ends in "~" or in a
// suffix below, optionally followed by ".gz", in any letter case. It is a
// safety net against a file added by accident, not a control. It refuses no
// other name.
func isBackupName(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(name), ".gz")
	switch path.Ext(base) {
	case ".sql", ".bak", ".dump", ".old", ".orig", ".swp", ".swo":
		return true
	}
	return strings.HasSuffix(base, "~")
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
