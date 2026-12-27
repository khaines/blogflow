package server

import (
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"syscall"

	"github.com/khaines/blogflow/internal/overlayfs"
)

const (
	// staticScanWarnLimit caps the WARN lines one scan prints. The totals still
	// count every file found, so a large tree cannot flood the log.
	staticScanWarnLimit = 20

	// staticScanEntryLimit caps the entries one scan visits. Hitting it sets
	// complete=false: there may be more files that were never looked at.
	staticScanEntryLimit = 10000

	// staticRoot is the directory this scan reports on.
	staticRoot = "static"
)

// StaticScanner reports what the /static/ mount refuses: hidden files, backup
// files and refused links. It also reports unreadable files, and counts the links
// to directories that it does not follow.
//
// It is a report, not a control. It changes nothing about what is served, and
// nothing about startup, readiness or a reload waits for it. It lists static/
// through the overlay and opens each entry through the same pieces that serve
// requests — the requested-name and backup-name predicates and the PublicSub
// view — so it cannot drift from the served behaviour; it has no rules of its
// own.
//
// `refused=0 unreadable=0 complete=true` means that, when the scan ran, no
// request under /static/ reached a refused file, except the names the scan skips.
// Anything else that is not looked at and not reported as refused sets
// complete=false: a linked directory that was not followed, a file or directory
// that could not be read, the entry cap, or a failed scan.
//
// A symlink named ..data anywhere in the merged listing counts as a mount. So a
// hand-made ..data link, or a real ..data or ..<timestamp> directory in a lower
// layer beside a mount, is skipped and not reported.
//
// Its opens record nothing in the overlay's negative cache, so a scan cannot
// change which layer serves a later request.
//
// One scan runs at a time. A trigger during a scan queues exactly one more, so
// the last INFO line describes the content that the latest reload published.
type StaticScanner struct {
	overlay fs.FS
	view    fs.FS
	logger  *slog.Logger

	mu      sync.Mutex
	running bool
	queued  bool
}

// NewStaticScanner returns a scanner for staticRoot: overlay is the layered
// filesystem (for listing), view is its public static view (for opening).
func NewStaticScanner(overlay, view fs.FS, logger *slog.Logger) *StaticScanner {
	return &StaticScanner{overlay: overlay, view: overlayfs.WithoutCacheWrites(view), logger: logger}
}

// Trigger starts a scan in the background, or queues exactly one more if a scan
// is already running. It never blocks the caller.
func (s *StaticScanner) Trigger() {
	if s == nil || s.overlay == nil || s.view == nil {
		return
	}
	s.mu.Lock()
	if s.running {
		s.queued = true
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()

	go s.run()
}

// run drains the queue: one scan, then one more for each trigger that arrived
// while it was running.
func (s *StaticScanner) run() {
	for {
		s.runOnce()
		s.mu.Lock()
		if s.queued {
			s.queued = false
			s.mu.Unlock()
			continue
		}
		s.running = false
		s.mu.Unlock()
		return
	}
}

// staticScanRun accumulates one scan.
type staticScanRun struct {
	logger     *slog.Logger
	refused    int
	unreadable int
	linkedDirs int
	named      int  // WARN lines printed so far
	visited    int  // entries looked at
	complete   bool // false when a cap or a failed directory hides files
}

func (s *StaticScanner) runOnce() {
	r := &staticScanRun{logger: s.logger, complete: true}
	defer func() {
		if rec := recover(); rec != nil {
			// The check never takes the process down and never blocks anything;
			// it reports what it managed to look at.
			s.logger.Error("static scan panicked", "panic", rec)
			r.complete = false
		}
		s.logger.Info("static scan completed",
			"refused", r.refused,
			"unreadable", r.unreadable,
			"linked_dirs_skipped", r.linkedDirs,
			"complete", r.complete,
		)
	}()
	s.walk(r)
}

// walk visits staticRoot and every real directory below it.
func (s *StaticScanner) walk(r *staticScanRun) {
	queue := []string{staticRoot}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]

		entries, err := fs.ReadDir(s.overlay, dir)
		if err != nil {
			// A directory that cannot be listed hides files, so the run is
			// incomplete either way. A refusal without an errno is the mount
			// refusing the directory itself; anything else is the host failing to
			// read it. ENOTDIR carries an errno, because a directory over a file of
			// the same name is not a disclosure.
			var errno syscall.Errno
			if overlayfs.IsRefusal(err) && !errors.As(err, &errno) {
				r.refused++
				r.warn("static file refused", dir, nil)
			} else {
				r.unreadable++
				r.warn("static file unreadable", dir, err)
			}
			r.complete = false
			continue
		}

		mount := isAtomicWriterMount(entries)
		stop := false
		for _, entry := range entries {
			r.visited++
			if r.visited > staticScanEntryLimit {
				r.complete = false
				stop = true
				break
			}
			name := entry.Name()
			full := dir + "/" + name
			switch {
			case overlayfs.IsDeniedEntryName(name):
				// .git and the reserved .blogflow- namespace: never published,
				// never reported (they are not operator accidents).
				continue
			case name == ".gitkeep" && entry.Type().IsRegular():
				// The scaffolding file, and only the file: a link with this name
				// can point at a dotfile.
				continue
			case mount && overlayfs.IsAtomicWriterName(name):
				// ..data and the ..<timestamp> directory of a Kubernetes mount:
				// plumbing, not content. Only when the listing really is a mount,
				// so a committed real ..data/ is reported below.
				continue
			}
			if entry.IsDir() {
				if strings.HasPrefix(name, ".") {
					// A hidden directory: one line for the directory itself, and
					// nothing below it is looked at. Descending would report every
					// file in it and could use up the WARN budget.
					r.refused++
					r.warn("static file refused", full, nil)
					continue
				}
				queue = append(queue, full)
				continue
			}
			s.classify(r, full)
		}
		if stop {
			return
		}
	}
}

// isAtomicWriterMount reports whether a listing is a Kubernetes atomic-writer
// mount, which is what carries ..data as a symlink. A symlink named ..data
// anywhere in the merged listing counts as a mount. So a hand-made ..data link,
// or a real ..data or ..<timestamp> directory in a lower layer beside a mount, is
// skipped and not reported. A committed real directory named ..data in a listing
// with no ..data link is content, and is reported like any other hidden
// directory.
func isAtomicWriterMount(entries []fs.DirEntry) bool {
	for _, entry := range entries {
		if entry.Name() == "..data" && entry.Type()&fs.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// classify reports one non-directory entry.
func (s *StaticScanner) classify(r *staticScanRun, full string) {
	rel := strings.TrimPrefix(full, staticRoot+"/")

	// The requested-name rule first, as safeStaticFS applies it to a request. The
	// view below would accept a hidden link to a public file.
	if !isPublicStaticPath(rel) {
		r.refused++
		r.warn("static file refused", full, nil)
		return
	}

	f, err := s.view.Open(rel)
	switch {
	case err == nil:
		info, statErr := f.Stat()
		_ = f.Close()
		if statErr != nil {
			r.unreadable++
			r.complete = false
			r.warn("static file unreadable", full, statErr)
			return
		}
		if info.IsDir() {
			// A link to a directory. Links are not followed, so nothing below it
			// was looked at: the run cannot claim an all-clear.
			r.linkedDirs++
			r.complete = false
		} else if isBackupName(rel) {
			// Asked after the open: a linked directory with such a name is counted
			// as skipped.
			r.refused++
			r.warn("static file refused", full, nil)
		}
	case errors.Is(err, fs.ErrNotExist):
		// A dangling link, or a file that went away while the scan ran.
	case overlayfs.IsRefusal(err):
		r.refused++
		r.warn("static file refused", full, nil)
	case isBackupName(rel):
		// The server refuses the name, but this can be a link to a directory
		// that nobody looked into.
		r.refused++
		r.complete = false
		r.warn("static file refused", full, err)
	default:
		r.unreadable++
		r.complete = false
		r.warn("static file unreadable", full, err)
	}
}

// warn prints one line, up to staticScanWarnLimit per run. The path is logged;
// a link target and file content never are.
func (r *staticScanRun) warn(msg, path string, err error) {
	if r.named >= staticScanWarnLimit {
		return
	}
	r.named++
	if err != nil {
		r.logger.Warn(msg, "path", path, "error", staticErrorText(err))
		return
	}
	r.logger.Warn(msg, "path", path)
}

// staticErrorText is the system error text alone: "permission denied", not the
// path a *fs.PathError wraps. It unwraps to the innermost error, because that is
// the one without a path in it.
func staticErrorText(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err.Error()
		}
		err = next
	}
}
