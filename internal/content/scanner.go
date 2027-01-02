package content

import (
	"context"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/khaines/blogflow/internal/overlayfs"
	"github.com/khaines/blogflow/internal/urlpath"
)

// Post represents a fully processed blog post.
type Post struct {
	FrontMatter
	Slug        string
	Content     template.HTML // rendered HTML from markdown
	Summary     string        // truncated plain text
	ReadingTime int           // minutes
	Path        string        // original .md file path relative to content root
}

// PlainText returns the canonical plain-text representation of the post's
// rendered HTML body: HTML tags stripped and entities unescaped, using the
// same state-machine extractor that produces post summaries. This is the
// single source of truth for body text consumed by full-text search
// tokenization and excerpt generation.
//
// It is derived on every call and not cached on the post. Keeping the text of
// every indexed post would add memory that max_index_bytes does not limit (the
// index's logical estimate counts postings and metadata, not body text), and it
// would double during a rebuild when two generations are live. Search strips the
// HTML of each result it shows, at most max_results times per request (20 by
// default), which is cheaper than holding every body for the life of the index.
func (p *Post) PlainText() string {
	return stripHTML(string(p.Content))
}

// mermaidBlock matches the opening tags that the renderer writes for a code
// block that mermaid-init.js draws (pre code.language-mermaid).
var mermaidBlock = regexp.MustCompile(`<pre><code class="(?:[^"]*[\t\n\f\r ])?language-mermaid[\t\n\f\r "]`)

// HasMermaid reports whether the post body holds a Mermaid diagram. The first
// test is there because the expression is slow on a large page of code blocks.
func (p *Post) HasMermaid() bool {
	body := string(p.Content)
	return strings.Contains(body, "language-mermaid") && mermaidBlock.MatchString(body)
}

// Index is the in-memory content index, built by scanning the content directory.
type Index struct {
	Posts      []*Post            // sorted by date descending
	BySlug     map[string]*Post   // O(1) slug lookup
	ByTag      map[string][]*Post // posts by tag
	ByYear     map[int][]*Post    // posts by year
	Pages      []*Post            // static pages (from pages/ dir), sorted by weight asc then title
	PageBySlug map[string]*Post   // O(1) page slug lookup
	scanErrors []error            // collected errors in best-effort mode
}

// Errors returns any errors collected during a best-effort scan.
// Returns nil when scanning in strict (default) mode or when no errors occurred.
// The returned slice is a copy; callers may safely modify it.
func (idx *Index) Errors() []error {
	if len(idx.scanErrors) == 0 {
		return nil
	}
	out := make([]error, len(idx.scanErrors))
	copy(out, idx.scanErrors)
	return out
}

// ScanOption configures scanning behavior.
type ScanOption func(*scanConfig)

type scanConfig struct {
	bestEffort bool
}

// WithBestEffort enables best-effort scanning mode. Walk errors, vanished files,
// duplicate slugs, and slug conflicts are collected instead of aborting the scan.
// The partial Index is returned along with a nil error; call Index.Errors()
// to retrieve all collected errors.
func WithBestEffort() ScanOption {
	return func(c *scanConfig) {
		c.bestEffort = true
	}
}

// Scanner walks a content filesystem and builds an Index.
type Scanner struct {
	renderer   *Renderer
	logger     *slog.Logger
	postsDir   string // default: "posts"
	pagesDir   string // default: "pages"
	summaryLen int    // default: 200
}

// discardHandler is a slog.Handler that discards all log records.
type discardHandler struct{}

func (discardHandler) Enabled(_ context.Context, _ slog.Level) bool  { return false }
func (discardHandler) Handle(_ context.Context, _ slog.Record) error { return nil }
func (discardHandler) WithAttrs(_ []slog.Attr) slog.Handler          { return discardHandler{} }
func (discardHandler) WithGroup(_ string) slog.Handler               { return discardHandler{} }

// NewScanner creates a content scanner.
// If logger is nil, a no-op logger is used.
func NewScanner(renderer *Renderer, postsDir, pagesDir string, summaryLen int, logger *slog.Logger) *Scanner {
	if postsDir == "" {
		postsDir = "posts"
	}
	if pagesDir == "" {
		pagesDir = "pages"
	}
	if summaryLen <= 0 {
		summaryLen = 200
	}
	if logger == nil {
		logger = slog.New(discardHandler{})
	}
	return &Scanner{renderer: renderer, logger: logger, postsDir: postsDir, pagesDir: pagesDir, summaryLen: summaryLen}
}

// ScanContext walks the given fs.FS and builds a content Index, recording
// an OpenTelemetry span for the operation. It behaves identically to Scan
// but accepts a context for trace propagation.
func (s *Scanner) ScanContext(ctx context.Context, contentFS fs.FS, opts ...ScanOption) (*Index, error) {
	tracer := otel.Tracer("github.com/khaines/blogflow/content")
	_, span := tracer.Start(ctx, "content.Scan")
	defer span.End()

	start := time.Now()
	idx, err := s.Scan(contentFS, opts...)
	duration := time.Since(start)

	if err != nil {
		// No error text on the span: a scan error can quote a slug from front
		// matter, and the export filter covers neither status text nor events.
		span.SetStatus(codes.Error, "content scan failed")
		return nil, err
	}

	var errCount int
	if errs := idx.Errors(); errs != nil {
		errCount = len(errs)
	}

	span.SetAttributes(
		attribute.Int("content.posts_found", len(idx.Posts)),
		attribute.Int("content.pages_found", len(idx.Pages)),
		attribute.Int("content.errors_skipped", errCount),
		attribute.Int64("content.duration_ms", duration.Milliseconds()),
	)

	return idx, nil
}

// Scan walks the given fs.FS and builds a content Index.
// Only processes .md files. Skips drafts. Skips files without front matter.
// Individual file parse errors are logged at WARN level and skipped.
// An absent posts or pages directory holds no content, but a file or directory
// that disappears after the scan found it fails the scan. A linked file is
// skipped instead.
// A linked directory below a scan directory is left out and logged as "skipping
// linked directory", except a name that starts with ".." or ends in ".md" (such
// a link is handled as a file). An atomic-writer mount is skipped as plumbing
// at any depth in the walk: a "..<timestamp>" directory is not walked when its
// parent directory's listing carries a "..data" symlink.
//
// Pass WithBestEffort() to collect errors instead of failing fast.
// In best-effort mode, the partial Index is returned with a nil error;
// call Index.Errors() to retrieve all collected errors.
func (s *Scanner) Scan(contentFS fs.FS, opts ...ScanOption) (*Index, error) {
	var cfg scanConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	start := time.Now()
	s.logger.Info("content scan started",
		"posts_dir", s.postsDir,
		"pages_dir", s.pagesDir,
		"best_effort", cfg.bestEffort,
	)

	idx := &Index{
		BySlug:     make(map[string]*Post),
		ByTag:      make(map[string][]*Post),
		ByYear:     make(map[int][]*Post),
		PageBySlug: make(map[string]*Post),
	}

	// Skip tallies are kept even when a directory walk returns an error that a
	// best-effort scan swallows, so the published gauge describes what was
	// actually left out of the index.
	skips := newSkipCounts()

	var blockedTotal, linkedDirsTotal int

	// Posts first: a root seen here and missing at its walk has disappeared.
	_, postsErr := fs.Stat(contentFS, s.postsDir)
	_, pagesErr := fs.Stat(contentFS, s.pagesDir)

	// Scan posts
	blocked, linked, err := s.scanDir(contentFS, s.postsDir, idx, false, cfg.bestEffort, !errors.Is(postsErr, fs.ErrNotExist), skips)
	blockedTotal += blocked
	linkedDirsTotal += linked
	if err != nil {
		return nil, scanError(false, err)
	}

	// Scan pages
	blocked, linked, err = s.scanDir(contentFS, s.pagesDir, idx, true, cfg.bestEffort, !errors.Is(pagesErr, fs.ErrNotExist), skips)
	blockedTotal += blocked
	linkedDirsTotal += linked
	if err != nil {
		return nil, scanError(true, err)
	}

	errCount := sumSkips(skips)

	// Detect post/page cross-namespace slug collisions
	for slug, page := range idx.PageBySlug {
		if post, ok := idx.BySlug[slug]; ok {
			conflictErr := fmt.Errorf("slug conflict: page %s and post %s share slug %q", page.Path, post.Path, slug)
			if cfg.bestEffort {
				idx.scanErrors = append(idx.scanErrors, conflictErr)
			} else {
				return nil, conflictErr
			}
		}
	}

	// Sort posts by date descending
	sort.SliceStable(idx.Posts, func(i, j int) bool {
		return idx.Posts[i].Date.After(idx.Posts[j].Date)
	})

	// Sort pages by weight ascending, then title alphabetically as tiebreaker
	sort.SliceStable(idx.Pages, func(i, j int) bool {
		if idx.Pages[i].Weight != idx.Pages[j].Weight {
			return idx.Pages[i].Weight < idx.Pages[j].Weight
		}
		return strings.ToLower(idx.Pages[i].Title) < strings.ToLower(idx.Pages[j].Title)
	})

	// Rebuild secondary indexes from sorted Posts for deterministic ordering
	idx.ByTag = make(map[string][]*Post)
	idx.ByYear = make(map[int][]*Post)
	for _, post := range idx.Posts {
		for _, tag := range post.Tags {
			// One key per tag: /tags/Go and /tags/go are the same page, and
			// the handler reduces the requested spelling the same way.
			key := urlpath.TagKey(tag)
			if key != "" {
				idx.ByTag[key] = append(idx.ByTag[key], post)
			}
		}
		idx.ByYear[post.Date.Year()] = append(idx.ByYear[post.Date.Year()], post)
	}

	s.logger.Info("content scan completed",
		"posts", len(idx.Posts),
		"pages", len(idx.Pages),
		"errors_skipped", errCount,
		"collected_errors", len(idx.scanErrors),
		"blocked_destinations", blockedTotal,
		"linked_dirs_skipped", linkedDirsTotal,
		"duration", time.Since(start),
	)

	// Only a scan that publishes an index updates the gauge. A scan that fails
	// leaves the previous index serving, so its skip counts are still the truth.
	setScanSkips(skips)

	return idx, nil
}

// skip records one content file left out of the index: one stable message, one
// stable reason label, and a non-empty error on every reason. sizeBytes is
// negative when the size is unknown; maxBytes is only logged for a size refusal
// and is the limit that was actually exceeded.
func (s *Scanner) skip(skips map[string]int, reason, filePath string, err error, sizeBytes, maxBytes int64) {
	skips[reason]++
	attrs := []any{"reason", reason, "path", filePath, "error", err}
	if sizeBytes >= 0 {
		attrs = append(attrs, "size_bytes", sizeBytes)
	}
	if maxBytes > 0 {
		attrs = append(attrs, "max_bytes", maxBytes)
	}
	s.logger.Warn("skipping file", attrs...)
}

// scanError says which walk failed, and whether something disappeared.
func scanError(isPage bool, err error) error {
	what := "scanning posts"
	if isPage {
		what = "scanning pages"
	}
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: a file or directory disappeared during the scan; if this error comes back, check the content volume: %w", what, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// scanDir walks a directory, logging and skipping individual file parse errors.
// Skips are tallied into skips by reason. A walk error is not a skipped file:
// in best-effort mode it is collected in idx.scanErrors and the walk continues.
// existed is false only if dir was absent when the scan started.
// When bestEffort is true, duplicate slug errors are collected in idx.scanErrors
// instead of stopping the scan. It returns the count of blocked link and image
// destinations and of linked directories left out.
//
// A linked directory below dir is left out — the walk does not enter it — and
// logged as "skipping linked directory" with its walk path, except a name that
// starts with "..", which Kubernetes creates for its ConfigMap and Secret
// mounts. The mount check runs only inside this walk: a "..data" symlink beside
// a "..<timestamp>"-named directory suppresses that directory; it cannot
// publish or read outside the tree, and a "..data" symlink that is itself
// refused by the overlay still counts as a mount.
func (s *Scanner) scanDir(contentFS fs.FS, dir string, idx *Index, isPage, bestEffort, existed bool, skips map[string]int) (int, int, error) {
	blockedTotal := 0
	linkedDirs := 0
	err := fs.WalkDir(contentFS, dir, func(filePath string, d fs.DirEntry, err error) error {
		if err != nil {
			if d == nil && !existed && errors.Is(err, fs.ErrNotExist) {
				return nil // the stat of dir itself: no content
			}
			if bestEffort {
				walkErr := fmt.Errorf("walk error at %s: %w", filePath, err)
				if errors.Is(err, fs.ErrNotExist) {
					walkErr = scanError(isPage, err)
				}
				idx.scanErrors = append(idx.scanErrors, walkErr)
				return nil
			}
			return err
		}
		if d.IsDir() {
			// The real ..<timestamp> directory of an atomic-writer mount is
			// plumbing: the files it holds are linked through ..data and read
			// under their own names, so walking it too would publish every post
			// twice. Skip it only when the directory's own listing really is a
			// mount, so a committed real ..data/ stays content. The check never
			// runs at the walk root: the content root's listing is outside this
			// walk, so a scan directory that is itself atomic-writer-named —
			// only a programmatic caller can configure one — is still walked.
			if filePath != dir && overlayfs.IsAtomicWriterName(d.Name()) && isAtomicWriterMount(contentFS, path.Dir(filePath)) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(filePath, ".md") {
			// A linked directory here is left out without the walk entering it:
			// log it, except for the names Kubernetes creates for its mounts.
			// A stat that fails proves nothing — a broken link and a refused
			// entry stay silent, as they are. A link named *.md keeps the
			// read-error skip below, whatever it leads to.
			if d.Type()&fs.ModeSymlink != 0 && !strings.HasPrefix(d.Name(), "..") {
				if info, statErr := fs.Stat(contentFS, filePath); statErr == nil && info.IsDir() {
					linkedDirs++
					s.logger.Warn("skipping linked directory", "path", filePath)
				}
			}
			return nil
		}

		data, err := readContentFile(contentFS, filePath)
		if err != nil {
			var tooLarge *contentFileTooLargeError
			if errors.As(err, &tooLarge) {
				s.skip(skips, skipReasonSize, filePath, err, tooLarge.Size, tooLarge.Max)
				return nil
			}
			// A listed file is gone: the content changed under the scan. A link
			// can lead nowhere for good, so linked files still skip, as do the
			// files at the top of a ConfigMap mount, which lists them as links.
			if errors.Is(err, fs.ErrNotExist) && d.Type()&fs.ModeSymlink == 0 {
				if !bestEffort {
					return err
				}
				idx.scanErrors = append(idx.scanErrors, scanError(isPage, err))
			}
			s.skip(skips, skipReasonRead, filePath, err, -1, 0)
			return nil
		}

		fm, body, err := ParseFrontMatter(data)
		if err != nil {
			s.skip(skips, skipReasonParse, filePath, err, int64(len(data)), 0)
			return nil
		}
		if fm == nil {
			return nil // no front matter block: not published, not a skip
		}
		if fm.Draft {
			return nil // drafts are intentionally unpublished, not a skip
		}

		if !isPage && fm.Date.IsZero() {
			s.skip(skips, skipReasonParse, filePath, errPostMissingDate, int64(len(data)), 0)
			return nil
		}

		// Render markdown
		rendered, blocked, err := s.renderer.render(body)
		if err != nil {
			if errors.Is(err, errRenderInputTooLarge) {
				s.skip(skips, skipReasonSize, filePath, err, int64(len(body)), maxRenderSize)
			} else {
				s.skip(skips, skipReasonRender, filePath, err, -1, 0)
			}
			return nil
		}

		// Build slug from front matter or filename.
		slug := fm.Slug
		fromFileName := slug == ""
		if fromFileName {
			slug = slugFromPath(filePath)
			if strings.Contains(slug, "/") || strings.Contains(slug, "\\") || strings.Contains(slug, "..") || strings.Contains(slug, "\x00") || strings.ContainsAny(slug, " \t") {
				s.skip(skips, skipReasonSlug, filePath, errInvalidSlug, -1, 0)
				return nil
			}
		}
		// Refuse a slug of only dots, or none at all: no link to it opens. The
		// router removes a dot segment before it matches, so /posts/. redirects
		// to /posts, and a browser normalises /posts/%2E to the same address, so
		// neither opens the post. (A client that sends /posts/%2E verbatim does
		// reach it, but nothing that BlogFlow or a browser writes can build that
		// request.) A file named ".md" leaves an empty slug, whose address is
		// /posts/, a 404 in every form. A slug such as ". ." is fine and stays
		// published, because /posts/.%20. resolves. The message follows the
		// origin: a file name is renamed or given a slug, a front matter slug is
		// changed.
		if strings.Trim(slug, ".") == "" {
			err := errSlugOnlyDots
			if fromFileName {
				err = errInvalidSlug
			}
			s.skip(skips, skipReasonSlug, filePath, err, -1, 0)
			return nil
		}

		// Drop the tags that cannot have a working link (urlpath.UsableTag): a
		// tag is not a file, so this drops part of the post, not the post. The
		// WARN below never names the refused values: they are author content.
		keptTags, refusedTags := dropUnusableTags(fm.Tags)
		if refusedTags > 0 {
			fm.Tags = keptTags
		}

		// Build summary (strip HTML, truncate)
		summary := truncateText(stripHTML(string(rendered)), s.summaryLen)

		// Calculate reading time
		readingTime := fm.ReadingTime
		if readingTime == 0 {
			readingTime = ReadingTimeMinutes(string(body))
		}

		post := &Post{
			FrontMatter: *fm,
			Slug:        slug,
			Content:     template.HTML(rendered), //nolint:gosec // G203: content is sanitized by goldmark (raw HTML stripped by default)
			Summary:     summary,
			ReadingTime: readingTime,
			Path:        filePath,
		}

		if isPage {
			if existing, ok := idx.PageBySlug[slug]; ok {
				dupeErr := fmt.Errorf("duplicate page slug %q: %s conflicts with %s", slug, filePath, existing.Path)
				if bestEffort {
					idx.scanErrors = append(idx.scanErrors, dupeErr)
					s.skip(skips, skipReasonSlug, filePath, dupeErr, -1, 0)
					return nil
				}
				return dupeErr
			}
			idx.Pages = append(idx.Pages, post)
			idx.PageBySlug[slug] = post
		} else {
			if existing, ok := idx.BySlug[slug]; ok {
				dupeErr := fmt.Errorf("duplicate post slug %q: %s conflicts with %s", slug, filePath, existing.Path)
				if bestEffort {
					idx.scanErrors = append(idx.scanErrors, dupeErr)
					s.skip(skips, skipReasonSlug, filePath, dupeErr, -1, 0)
					return nil
				}
				return dupeErr
			}
			idx.Posts = append(idx.Posts, post)
			idx.BySlug[slug] = post
		}

		// Logged after the file is in the index: a file skipped later (a duplicate
		// slug) must not produce a blocked line or add to the total.
		if blocked > 0 {
			s.logger.Warn("blocked link or image destinations",
				"path", filePath,
				"blocked_destinations", blocked,
			)
			blockedTotal += blocked
		}

		if refusedTags > 0 {
			s.logger.Warn("tags without a working link refused",
				"path", filePath,
				"refused_tags", refusedTags,
			)
		}

		return nil
	})
	return blockedTotal, linkedDirs, err
}

// isAtomicWriterMount reports whether dir's listing is a Kubernetes atomic-writer
// mount: overlayfs.IsAtomicWriterMount over one ReadDir of dir. The content scan
// pays one extra ReadDir per atomic-writer-named directory it meets (two per
// mount during a Kubernetes switch, while both timestamp directories stand).
// A listing that cannot be read is treated as not a mount: the walk proceeds as
// it does for any other directory, and a directory that then disappears fails
// the scan as it does today.
func isAtomicWriterMount(contentFS fs.FS, dir string) bool {
	entries, err := fs.ReadDir(contentFS, dir)
	if err != nil {
		return false
	}
	return overlayfs.IsAtomicWriterMount(entries)
}

// dropUnusableTags splits tags into the ones urlpath.UsableTag keeps and the
// count it refuses. A refused tag renders a link a reader, proxy or log cannot
// carry safely.
func dropUnusableTags(tags []string) (kept []string, refused int) {
	kept = make([]string, 0, len(tags))
	for _, tag := range tags {
		if urlpath.UsableTag(tag) {
			kept = append(kept, tag)
		} else {
			refused++
		}
	}
	return kept, refused
}

// The largest file the scanner will read. A file is front matter plus body, and
// each part already has its own limit, so the file limit is their sum plus the
// bytes the delimiters themselves occupy. Measuring the whole file against
// maxRenderSize alone would refuse a file whose body the renderer would accept,
// silently unpublishing a post at upgrade.
const (
	frontMatterOpenDelimiter  = len("---\r\n")
	frontMatterCloseDelimiter = len("\n---\r\n")

	// int64 because it is compared against, and handed to, file sizes.
	maxContentFileSize = int64(maxRenderSize + maxFrontMatterSize + frontMatterOpenDelimiter + frontMatterCloseDelimiter)
)

// errContentFileTooLarge is returned by readContentFile when a content file
// exceeds maxContentFileSize. It is distinguishable so the scan can report the
// size refusal separately from an I/O error.
var errContentFileTooLarge = errors.New("content file exceeds maximum size")

// errPostMissingDate is the skip error for a post without a date.
var errPostMissingDate = errors.New(`post has no date: add "date: YYYY-MM-DD" to the front matter`)

// errInvalidSlug is the skip error for a filename that cannot form a URL.
var errInvalidSlug = errors.New(`filename cannot be used as a URL: rename the file or set "slug" in the front matter`)

// errSlugOnlyDots is the skip error for a front matter slug of only dots. The
// value is not echoed: it is operator content, and the path is enough to fix it.
var errSlugOnlyDots = errors.New(`slug cannot be only dots: change "slug" in the front matter, or remove it to use the filename`)

// contentFileTooLargeError carries the size and the limit that was exceeded so
// the skip log can report both without re-stating the file.
type contentFileTooLargeError struct {
	Path string
	Size int64
	Max  int64
}

func (e *contentFileTooLargeError) Error() string {
	return fmt.Sprintf("%s: %s is %d bytes (limit %d)", errContentFileTooLarge, e.Path, e.Size, e.Max)
}

func (e *contentFileTooLargeError) Unwrap() error { return errContentFileTooLarge }

// readContentFile reads a markdown file without ever buffering more than
// maxContentFileSize bytes, no matter what the content repository contains.
//
// The size comes from the opened handle, not from a separate fs.Stat: two
// independent resolutions can answer for different overlay layers while a layer
// swap is in flight, which would refuse a live small post (see
// docs/engineering/design/overlay-filesystem.md, "TOCTOU mitigation"). An
// oversized file is refused before any of its content is read, so a committed
// 5 GB post costs one open and a metadata check per scan/reload. The read is
// additionally bounded by io.LimitReader because a handle's metadata is not
// authoritative on every fs.FS and the file can grow after it is opened; that
// backstop compares against the same limit as the metadata check.
func readContentFile(contentFS fs.FS, p string) ([]byte, error) {
	f, err := contentFS.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", p, err)
	}
	if info.Size() > maxContentFileSize {
		return nil, &contentFileTooLargeError{Path: p, Size: info.Size(), Max: maxContentFileSize}
	}

	data, err := io.ReadAll(io.LimitReader(f, maxContentFileSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxContentFileSize {
		return nil, &contentFileTooLargeError{Path: p, Size: int64(len(data)), Max: maxContentFileSize}
	}
	return data, nil
}

// slugFromPath generates a slug from a file path by stripping directory and extension.
func slugFromPath(p string) string {
	base := path.Base(p)
	return strings.TrimSuffix(base, path.Ext(base))
}

// stripHTML removes HTML tags using a simple state-machine approach.
func stripHTML(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
			continue
		}
		if r == '>' {
			inTag = false
			continue
		}
		if !inTag {
			b.WriteRune(r)
		}
	}
	return html.UnescapeString(b.String())
}

// truncateText shortens text to n runes at a word boundary.
func truncateText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	truncated := string(runes[:n])
	if idx := strings.LastIndex(truncated, " "); idx > 0 {
		truncated = truncated[:idx]
	}
	return truncated + "…"
}
