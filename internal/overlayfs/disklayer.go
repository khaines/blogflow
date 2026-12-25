package overlayfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// A directory layer is a small value that holds its paths and no open directory.
// Each operation opens the layer directory with os.OpenRoot, walks the requested
// name one element at a time inside the directories it holds open, and closes
// what it opened.
//
// The walk is the only resolver for Open, ReadFile, Stat, ReadDir and Resolve.
// For every element it refuses a denied name, looks at the entry without
// following it, and opens it only through the directory that holds it. A link is
// read and followed by the walk itself, inside the layer. After each open the walk
// looks at the entry again, while it holds the object: the entry must be that
// object itself. A number that was freed and used again cannot pass, because the
// held object keeps its number.
//
// It holds the layer directory and the directory it is in, so the descriptors a
// lookup uses do not grow with the depth. A ".." starts again at the layer
// directory and walks down under the same rules.

const (
	// maxLinksPerAttempt mirrors the kernel's own limit at the default of 40.
	maxLinksPerAttempt = 40
	// maxStepsPerAttempt bounds the elements one attempt walks, and every pending
	// element counts: a link target full of elements cannot make the walk
	// expensive, because such a walk could never succeed.
	maxStepsPerAttempt = 255
	// maxAttempts bounds how often a walk starts again when the tree changes.
	maxAttempts = 4
)

// errChanged reports that the tree changed during every attempt: a fault, not a
// refusal or a miss, so callers answer 500 and it never falls through.
var errChanged = errors.New("file changed while it was being opened")

// errEscapes reports a link that leads out of its layer. The text names the
// reason: a refused template stops the start and "invalid argument" says nothing.
var errEscapes = fmt.Errorf("link leads outside its directory: %w", fs.ErrInvalid)

// errTooManyLinks reports a link loop or a path over the element budget.
var errTooManyLinks = fmt.Errorf("too many links: %w", fs.ErrInvalid)

// errSpecialFile reports a pipe, socket or device: opening one can block.
var errSpecialFile = fmt.Errorf("not a regular file: %w", fs.ErrPermission)

// walkPoint names a step of the walk. A test sets diskLayer.hook to act exactly
// between two steps; nothing in production sets it.
type walkPoint int

const (
	// pointRooted is right after the layer directory was opened.
	pointRooted walkPoint = iota
	// pointSeen is right after an element was looked at, with its path.
	pointSeen
	// pointEntered is right after a directory element was opened and proven.
	pointEntered
	// pointOpened is right after the last element, or a directory, was opened
	// and before the second look at its name.
	pointOpened
)

// diskLayer is one directory layer: the layer directory with its links resolved,
// the path as the operator wrote it, and its cleaned form.
type diskLayer struct {
	dir        string // absolute, links resolved
	configured string // absolute, as the operator wrote it
	cleaned    string // configured without "//", "." and "..", or dir if that leads elsewhere
	// start is dir when the path names a git-sync checkout, and "" otherwise. It
	// is copied unchanged into every later value, so each relink is judged against
	// the directory of the start and a series of switches cannot walk away from
	// it.
	start string
	hook  func(p walkPoint, rel string)
}

// want says what the caller needs from the last element of the walk.
type want int

const (
	wantFile want = iota // open the file
	wantInfo             // look at it, open nothing
	wantDir              // open it as a directory handle
)

// newDiskLayer resolves p and checks that it is a directory this process can
// read, once, so that an unreadable layer stops the start.
//
// The path is resolved before anything else and is not cleaned first: a ".."
// after a link names the parent of the link's target, as the kernel reads it, and
// removing it as text names another directory. A path that does not lead to the
// directory it resolved to is refused.
func newDiskLayer(p string) (*diskLayer, error) {
	abs := p
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		// Not filepath.Join: it would remove a ".." that follows a link.
		abs = wd + string(filepath.Separator) + p
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	configuredInfo, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(configuredInfo, info) {
		return nil, errLinkChanged
	}
	if !info.IsDir() {
		return nil, errNotDirectory
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, err
	}
	if err := root.Close(); err != nil {
		return nil, err
	}
	// A cleaned spelling counts only if it leads to the same directory: cleaning
	// can move a path with ".." in it.
	cleaned := filepath.Clean(abs)
	if again, err := filepath.EvalSymlinks(cleaned); err != nil || again != resolved {
		cleaned = resolved
	}
	layer := &diskLayer{dir: resolved, configured: strings.TrimRight(abs, "/"), cleaned: cleaned}
	if CheckoutRevision(layer.configured, layer.dir) != "" {
		layer.start = layer.dir
	}
	return layer, nil
}

// commitHash matches a full git hash: the leaf element of the directory that a
// git-sync link names.
var commitHash = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// CheckoutRevision returns the commit hash that a linked directory is a checkout
// of, and "" when it names no checkout.
func CheckoutRevision(configured, dir string) string {
	if i := checkoutElement(configured, dir); i >= 0 {
		return strings.Split(dir, string(filepath.Separator))[i]
	}
	return ""
}

// checkoutElement returns the index of the last element of dir that is a full git
// hash and that does not occur in configured, and -1 when there is none. A hash
// the operator wrote in the path is not mistaken for a checkout.
func checkoutElement(configured, dir string) int {
	configured = absoluteForm(configured)
	elems := strings.Split(absoluteForm(dir), string(filepath.Separator))
	for i := len(elems) - 1; i >= 0; i-- {
		if !commitHash.MatchString(elems[i]) {
			continue
		}
		if elementOf(configured, elems[i]) {
			continue
		}
		return i
	}
	return -1
}

// absoluteForm returns p as an absolute path, cleaned, or p itself when the
// working directory cannot be read. A relative configured path has to be
// compared with a resolved directory in the same form.
func absoluteForm(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return filepath.Clean(abs)
}

// elementOf reports whether p holds e as one of its path elements.
func elementOf(p, e string) bool {
	for _, element := range strings.Split(p, string(filepath.Separator)) {
		if element == e {
			return true
		}
	}
	return false
}

// relink resolves the configured path again and returns the value a layer should
// have. It returns d itself when the path named no checkout at the start, or when
// it still leads to the same directory. A target that allowedTarget refuses, or
// that cannot be read, is an error.
func (d *diskLayer) relink() (*diskLayer, error) {
	if d.start == "" {
		return d, nil
	}
	// The first resolve only says whether anything changed, so that an unchanged
	// link costs one call and no directory is built.
	resolved, err := filepath.EvalSymlinks(d.configured)
	if err != nil {
		return nil, reasonOf(err)
	}
	if resolved == d.dir {
		return d, nil
	}
	next, err := newDiskLayer(d.configured)
	if err != nil {
		return nil, reasonOf(err)
	}
	if next.dir == d.dir {
		return d, nil
	}
	if err := allowedTarget(d.configured, d.start, next.dir); err != nil {
		return nil, err
	}
	next.start = d.start
	return next, nil
}

// allowedTarget reports whether a switch from start to next may be followed: the
// same path, with the checkout element of the start replaced by another full
// commit hash and every other element equal. configured only decides which
// element is the checkout's.
func allowedTarget(configured, start, next string) error {
	if next == start {
		return nil
	}
	index := checkoutElement(configured, start)
	if index < 0 {
		return errTargetRefused
	}
	a := strings.Split(absoluteForm(start), string(filepath.Separator))
	b := strings.Split(absoluteForm(next), string(filepath.Separator))
	if len(a) != len(b) || index >= len(b) {
		return errTargetRefused
	}
	if !commitHash.MatchString(b[index]) {
		return errTargetRefused
	}
	for i := range a {
		if i != index && a[i] != b[i] {
			return errTargetRefused
		}
	}
	return nil
}

// reasonOf reduces an error of newDiskLayer to the reason a caller logs: the
// errno, or one fixed text. It never carries a path.
func reasonOf(err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Err != nil {
		return pathErr.Err
	}
	return err
}

// Open implements fs.FS.
func (d *diskLayer) Open(name string) (fs.File, error) {
	return d.open(name, nil)
}

// Stat implements fs.StatFS. It returns the entry that the walk looked at and
// opens nothing.
func (d *diskLayer) Stat(name string) (fs.FileInfo, error) {
	_, info, err := d.lookup("stat", name, wantInfo, nil)
	return info, err
}

// ReadDir implements fs.ReadDirFS. It lists through the directory handle that
// the walk proved.
func (d *diskLayer) ReadDir(name string) ([]fs.DirEntry, error) {
	f, _, err := d.lookup("readdir", name, wantDir, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	dir, ok := f.(fs.ReadDirFile)
	if !ok {
		return nil, pathError("readdir", name, syscall.ENOTDIR)
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, pathError("readdir", name, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

// open is Open with the caller's resolved-path policy: allow is called with the
// path name resolves to inside the layer, and false refuses the name.
func (d *diskLayer) open(name string, allow func(rel string) bool) (fs.File, error) {
	f, _, err := d.lookup("open", name, wantFile, allow)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// lookup runs the walk until it succeeds, the tree stops changing, or the
// attempt budget ends, and rebuilds every error as a *fs.PathError that names
// the overlay path and never a host path.
func (d *diskLayer) lookup(op, name string, w want, allow func(rel string) bool) (fs.File, fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}

	base := path.Base(name)
	missingAfterLink := false
	for attempt := 0; attempt < maxAttempts; attempt++ {
		f, info, links, err := d.walk(name, w, allow)
		switch {
		case err == nil:
			info = namedInfo{FileInfo: info, name: base}
			var out fs.File
			if f != nil {
				out = &namedFile{File: f, info: info, name: name}
			}
			return out, info, nil
		case errors.Is(err, errChanged):
			continue
		case errors.Is(err, fs.ErrNotExist):
			if !links {
				// No link was followed: a lower layer may answer for the name.
				return nil, nil, pathError(op, name, err)
			}
			// A link was followed, and a Kubernetes mount can switch between the
			// link and its target: only a second such answer means it is missing.
			if missingAfterLink {
				return nil, nil, pathError(op, name, err)
			}
			missingAfterLink = true
		default:
			return nil, nil, pathError(op, name, err)
		}
	}
	// The budget ended before the tree held still or a miss was confirmed.
	return nil, nil, pathError(op, name, errChanged)
}

// walk is one attempt: the opened file, the entry it looked at, whether it
// followed a link, and the error. It holds the layer directory and the directory
// it is in, and closes the one it leaves.
func (d *diskLayer) walk(name string, w want, allow func(rel string) bool) (*os.File, fs.FileInfo, bool, error) {
	root, err := os.OpenRoot(d.dir)
	if err != nil {
		return nil, nil, false, d.openRootError(err)
	}
	cur := root
	// move makes next the directory the walk is in and closes the one it leaves.
	move := func(next *os.Root) {
		if cur != root {
			_ = cur.Close()
		}
		cur = next
	}
	defer func() {
		// A file the walk opened stays readable: a handle is its own descriptor.
		move(root)
		_ = root.Close()
	}()

	if d.hook != nil {
		d.hook(pointRooted, "")
	}
	if err := d.checkRoot(root); err != nil {
		return nil, nil, false, err
	}

	var names []string
	pending := strings.Split(name, "/")
	links := 0
	steps := 0

	for {
		if len(pending) == 0 {
			// The path ended on ".." or was empty: the object is the directory
			// the walk is in, and it goes through the same finish step.
			pending = []string{"."}
		}
		// Every pending element costs one step, so this walk could never succeed:
		// refusing it here keeps a long link target from being walked at all.
		if steps+len(pending) > maxStepsPerAttempt {
			return nil, nil, links > 0, errTooManyLinks
		}
		c := pending[0]
		pending = pending[1:]
		steps++
		if c == "" {
			continue
		}
		if c == "." && len(pending) > 0 {
			// A non-final "." names the directory the walk is in; entering it
			// would put "." into the path the caller's rule sees.
			continue
		}
		if c == ".." {
			// Walk down to the parent again from the layer directory: nothing
			// that was held above is trusted.
			up := 1
			for len(pending) > 0 && pending[0] == ".." {
				up, steps, pending = up+1, steps+1, pending[1:]
			}
			if up > len(names) {
				return nil, nil, links > 0, errEscapes
			}
			keep := len(names) - up
			pending = append(names[:keep:keep], pending...)
			names = nil
			move(root)
			continue
		}
		if isDeniedName(c) {
			return nil, nil, links > 0, fs.ErrPermission
		}

		li, err := cur.Lstat(c)
		if err != nil {
			return nil, nil, links > 0, d.hostError(err, links, allow, name)
		}
		rel := path.Join(strings.Join(names, "/"), c)
		if d.hook != nil {
			d.hook(pointSeen, rel)
		}

		if li.Mode()&fs.ModeSymlink != 0 {
			links++
			if links > maxLinksPerAttempt {
				return nil, nil, true, errTooManyLinks
			}
			target, err := cur.Readlink(c)
			if err != nil {
				return nil, nil, true, d.hostError(changedOr(err), links, allow, name)
			}
			if path.IsAbs(target) || filepath.IsAbs(target) {
				rest, ok := d.inLayer(target)
				if !ok {
					return nil, nil, true, errEscapes
				}
				// Restart at the root: a replaced target can contain a "..".
				names = nil
				move(root)
				pending = append(strings.Split(rest, "/"), pending...)
				continue
			}
			pending = append(strings.Split(target, "/"), pending...)
			continue
		}

		if len(pending) > 0 {
			if !li.IsDir() {
				return nil, nil, links > 0, syscall.ENOTDIR
			}
			sub, err := d.enter(cur, c, rel)
			if err != nil {
				return nil, nil, links > 0, d.hostError(err, links, allow, name)
			}
			move(sub)
			names = append(names, c)
			continue
		}

		// The last element: the caller's rule, the type rule, the open, the proof.
		if allow != nil && !allow(rel) {
			return nil, nil, links > 0, fs.ErrPermission
		}
		if w == wantInfo {
			return nil, li, links > 0, nil
		}
		if w == wantDir && !li.IsDir() {
			return nil, nil, links > 0, syscall.ENOTDIR
		}
		if !li.IsDir() && !li.Mode().IsRegular() {
			return nil, nil, links > 0, errSpecialFile
		}
		f, fi, err := d.openLast(cur, c, rel, li.Mode().Type())
		if err != nil {
			// The rule allowed this name, so an error from the host is the
			// host's own. It is not turned into a refusal.
			return nil, nil, links > 0, err
		}
		return f, fi, links > 0, nil
	}
}

// enter opens a directory element and proves it is the object that was looked at:
// errChanged when the tree moved, the host's own error otherwise.
func (d *diskLayer) enter(cur *os.Root, c, rel string) (*os.Root, error) {
	sub, err := cur.OpenRoot(c)
	if err != nil {
		return nil, changedOr(err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = sub.Close()
		}
	}()
	held, err := sub.Stat(".")
	if err != nil {
		return nil, changedOr(err)
	}
	if d.hook != nil {
		d.hook(pointOpened, rel)
	}
	after, statErr := cur.Lstat(c)
	if statErr != nil {
		return nil, changedOr(statErr)
	}
	if !os.SameFile(held, after) {
		return nil, errChanged
	}
	if d.hook != nil {
		d.hook(pointEntered, rel)
	}
	ok = true
	return sub, nil
}

// openLast opens the last element and proves that it is the object that was looked
// at, with the type that was checked.
func (d *diskLayer) openLast(cur *os.Root, c, rel string, typ fs.FileMode) (*os.File, fs.FileInfo, error) {
	f, err := cur.OpenFile(c, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, changedOr(err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, changedOr(err)
	}
	if d.hook != nil {
		d.hook(pointOpened, rel)
	}
	// The second look: the name must lead to the held object, with the same type.
	after, statErr := cur.Lstat(c)
	if statErr != nil {
		return nil, nil, changedOr(statErr)
	}
	if !os.SameFile(info, after) || info.Mode().Type() != typ {
		return nil, nil, errChanged
	}
	ok = true
	return f, info, nil
}

// openRootError: a missing directory is a miss in this layer, a file is ENOTDIR,
// which callers treat as a refusal.
func (d *diskLayer) openRootError(err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return err
	}
	if info, statErr := os.Stat(d.dir); statErr == nil && !info.IsDir() {
		return syscall.ENOTDIR
	}
	return err
}

// checkRoot refuses a layer whose resolved directory, or a parent of it, has
// become a link, and starts again when it is no longer the directory the path
// names.
func (d *diskLayer) checkRoot(root *os.Root) error {
	resolved, err := filepath.EvalSymlinks(d.dir)
	if err != nil {
		// Gone since the open: a change, and the next attempt gets ENOENT from
		// os.OpenRoot. Not permitted, or an I/O error: the host's own error.
		return changedOr(err)
	}
	if resolved != d.dir {
		return errEscapes
	}
	at, err := os.Lstat(d.dir)
	if err != nil {
		return changedOr(err)
	}
	held, err := root.Stat(".")
	if err != nil {
		return changedOr(err)
	}
	if !os.SameFile(held, at) {
		// A real directory was put in place between the open and the check:
		// that is a change, not a refusal.
		return errChanged
	}
	return nil
}

// inLayer reports whether an absolute link target names this layer, by the path as
// the operator wrote it, resolved or cleaned, and returns the path to walk from the
// layer root. The path as written comes first, because it can start with the
// resolved one and climb back with "..". The target is not cleaned: a ".." in the
// rest must be walked.
func (d *diskLayer) inLayer(target string) (string, bool) {
	for _, p := range []string{d.configured, d.dir, d.cleaned} {
		if target == p {
			return ".", true
		}
		if strings.HasPrefix(target, p+"/") {
			return target[len(p)+1:], true
		}
	}
	return "", false
}

// hostError passes the host's own permission errors through, and turns them into a
// refusal when the caller set a resolved-path rule and either a link was followed
// or the rule refuses the requested name. Without a rule the host's error stays.
func (d *diskLayer) hostError(err error, links int, allow func(rel string) bool, name string) error {
	if !isHostPermissionErr(err) || allow == nil {
		return err
	}
	if links > 0 || !allow(name) {
		return fs.ErrPermission
	}
	return err
}

// changedOr reports an error after a successful look as a change, or as itself.
func changedOr(err error) error {
	if changedSinceLstat(err) {
		return errChanged
	}
	return err
}

// changedSinceLstat reports whether an error after a successful look at an
// element means the tree changed under the walk. A permission error, an I/O
// error and a descriptor exhaustion are the host's own and are reported.
func changedSinceLstat(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.ENOENT || errno == syscall.ENOTDIR ||
			errno == syscall.ELOOP || errno == syscall.EINVAL
	}
	// No errno at all: os.Root's own refusal to follow a link out of the
	// directory, or its "not a directory".
	return true
}

// pathError rebuilds an error as a *fs.PathError that names the overlay path and
// never a host path, keeping the cause so errors.Is and the errno survive.
func pathError(op, name string, err error) error {
	// The errno first: syscall.EACCES matches fs.ErrPermission, and keeping the
	// errno is what tells a host permission failure (403) from a refusal (404).
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return &fs.PathError{Op: op, Path: name, Err: errno}
	}
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Err != nil {
		return &fs.PathError{Op: op, Path: name, Err: pe.Err}
	}
	return &fs.PathError{Op: op, Path: name, Err: err}
}

// namedInfo reports the base of the requested name, not the name of the target
// a link led to, so net/http picks the content type from the address that was
// requested.
type namedInfo struct {
	fs.FileInfo
	name string
}

func (i namedInfo) Name() string { return i.name }

// namedFile is the handle the walk returns. It embeds *os.File, so Seek and ReadAt
// stay, and reports the requested name. Errors of Read and ReadDir name the overlay
// path; errors of Seek, ReadAt and Close still name the host path.
type namedFile struct {
	*os.File
	info fs.FileInfo
	name string // the requested name, inside the overlay
}

func (f *namedFile) Stat() (fs.FileInfo, error) { return f.info, nil }

// Read names the overlay path in an error. io.EOF is returned unchanged.
func (f *namedFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, pathError("read", f.name, err)
	}
	return n, err
}

// ReadDir lists the directory and names the overlay path in an error.
func (f *namedFile) ReadDir(n int) ([]fs.DirEntry, error) {
	entries, err := f.File.ReadDir(n)
	if err != nil && !errors.Is(err, io.EOF) {
		return entries, pathError("readdir", f.name, err)
	}
	return entries, err
}

var _ fs.ReadDirFS = (*diskLayer)(nil)
