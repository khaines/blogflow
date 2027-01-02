package overlayfs

import (
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// atomicWriterDir matches the directory the Kubernetes atomic writer creates for
// a ConfigMap or Secret mount. It calls os.MkdirTemp(dir, "..2006_01_02_15_04_05.")
// and links every file through ..data into that directory, so a mounted file
// resolves as <ts>/<name> with one dot-prefixed element in the middle of the
// path. It is the only dot-prefixed element a served file may resolve through.
//
// ..data itself is never exempt: the atomic writer always makes it a symlink, so
// it never appears in a fully resolved path. A real directory named ..data can
// only be committed to a repository, and it stays refused.
var atomicWriterDir = regexp.MustCompile(`^\.\.\d{4}_\d{2}_\d{2}_\d{2}_\d{2}_\d{2}\.\d+$`)

// PublicSub returns a view of dir in which only public paths are published: no
// element of the path that a name resolves to inside its layer may begin with ".",
// except for the single atomic-writer directory a Kubernetes mount inserts. A view
// of "." also accepts a hidden name that is not a link, because an operator named
// that file in configuration.
//
// This view holds the resolved-path rule. The layer's walk decides it before the
// file is opened, so the path that is checked is the path that is served.
// internal/server's safeStaticFS adds the requested-name rule, the backup-name
// rule, the regular-file rule and the HTTP error mapping on top. This view alone
// judges the path that a name resolves to: in a view of a subdirectory, a hidden
// name that is not a link is refused, but a hidden link to a public file is
// served, and safeStaticFS is what refuses that name.
//
// The view also refuses anything that is neither a directory nor a regular file —
// a named pipe, a socket or a device — before it opens it, because opening a pipe
// blocks until a writer appears. safeStaticFS's regular-file rule still handles
// directories, which are opened and refused there.
//
// A host permission error is not a refusal: a path that names no link and stops on
// a file or a directory the process may not read or enter is the host's own error
// (the caller answers 403), so a permission mistake is not reported as a hidden
// file. A file the process may not read keeps that error through a link too; a
// path that goes through a link into such a directory stays a refusal. The rule is
// decided before the file is opened.
//
// The view offers Open and ReadFile only. It deliberately has no Stat, ReadDir or
// other door: listing goes through the overlay itself, and the static scan (see
// internal/server) does that on purpose.
//
// Templates, posts, pages and site.yaml are read without this view, by decision
// (overlay-filesystem.md, §2.7).
func (o *OverlayFS) PublicSub(dir string) (fs.FS, error) {
	clean := path.Clean("/" + dir)[1:] // "static/", "./", "/" -> "static", ".", ""
	if clean == "" {
		clean = "."
	}
	if !fs.ValidPath(clean) {
		return nil, &fs.PathError{Op: "sub", Path: dir, Err: fs.ErrInvalid}
	}
	return publicSub{o: o, dir: clean}, nil
}

// IsAtomicWriterName reports whether name is an entry of a Kubernetes atomic
// writer mount: ..data, or the ..<timestamp> directory it links to. Such entries
// are mount plumbing rather than content, so the static check does not report
// them.
func IsAtomicWriterName(name string) bool {
	return name == "..data" || atomicWriterDir.MatchString(name)
}

// IsAtomicWriterMount reports whether a directory listing is a Kubernetes
// atomic-writer mount, which is what carries ..data as a symlink. A symlink
// named ..data anywhere in the listing counts as a mount: the predicate looks
// at the entry's name and type alone and resolves no target, so a hand-made
// ..data link, or a real ..data or ..<timestamp> directory in a lower layer
// beside a mount, counts as a mount too. A committed real directory named
// ..data in a listing with no ..data link is not a mount: it is content.
//
// It is a pure predicate over entries: it opens nothing and adds no door to
// PublicSub, whose "no other door" contract stays true.
func IsAtomicWriterMount(entries []fs.DirEntry) bool {
	for _, entry := range entries {
		if entry.Name() == "..data" && entry.Type()&fs.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// publicSub is the view PublicSub returns.
type publicSub struct {
	o       *OverlayFS
	dir     string // slash path inside the overlay, "." for the root
	noStore bool   // true only for the view WithoutCacheWrites returns
}

// Open opens name through the overlay with the resolved-path rule applied.
func (p publicSub) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	full := name
	if p.dir != "." {
		full = p.dir + "/" + name
	}
	return p.o.open(full, func(resolved string) bool { return p.allows(full, resolved) }, !p.noStore)
}

// ReadFile reads name through the same rule. It is bounded by readAll, because a
// plain Open on this view would let a caller read a file of any size.
func (p publicSub) ReadFile(name string) ([]byte, error) {
	f, err := p.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readAll(f)
}

// allows applies the resolved-path rule for this view.
//
// A path that did not move (resolved == requested) is the operator's own choice
// only in the root view, which is what the static homepage uses to serve a file
// named in configuration. The /static/ view refuses a hidden name that did not
// move: a lower, non-disk layer (the embedded defaults) reports the requested path
// as its own resolution, and would otherwise publish it.
func (p publicSub) allows(requested, resolved string) bool {
	if resolved == requested {
		if p.dir == "." {
			return true // the homepage names the file in configuration
		}
		return !hasDotElement(requested)
	}
	return isPublicResolved(requested, resolved)
}

// WithoutCacheWrites returns the same view with the same rules, except that its
// opens record nothing in the overlay's negative cache. The static scan uses it:
// a recorded miss would hide a file added later to a higher layer until the next
// content reload. Any other filesystem is returned unchanged.
func WithoutCacheWrites(view fs.FS) fs.FS {
	if p, ok := view.(publicSub); ok {
		p.noStore = true // p is a copy; the caller's view is not changed
		return p
	}
	return view
}

// isPublicResolved reports whether the path a name resolved to may be published.
// requested is the full path that was asked for; resolved is the path inside the
// layer, slash-separated and relative to the layer root, and it differs from
// requested (see allows).
//
// A resolved path is public when it has no dot-prefixed element at all, or when
// exactly one element of it is the atomic writer's timestamp directory and
// removing that element gives back the requested path. Anything else is refused.
func isPublicResolved(requested, resolved string) bool {
	elems := strings.Split(resolved, "/")
	timestamp := -1
	for i, elem := range elems {
		if !strings.HasPrefix(elem, ".") {
			continue
		}
		if !atomicWriterDir.MatchString(elem) {
			return false
		}
		if timestamp >= 0 {
			return false // at most one exemption
		}
		timestamp = i
	}
	if timestamp < 0 {
		return true
	}
	without := make([]string, 0, len(elems)-1)
	without = append(without, elems[:timestamp]...)
	without = append(without, elems[timestamp+1:]...)
	return strings.Join(without, "/") == requested
}

// hasDotElement reports whether any element of a slash-separated path begins
// with a dot.
func hasDotElement(name string) bool {
	for _, elem := range strings.Split(name, "/") {
		if strings.HasPrefix(elem, ".") {
			return true
		}
	}
	return false
}
