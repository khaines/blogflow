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
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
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
func (p *Post) PlainText() string {
	return stripHTML(string(p.Content))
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

// WithBestEffort enables best-effort scanning mode. Parse errors, duplicate
// slugs, and slug conflicts are collected instead of aborting the scan.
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
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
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

	var errCount int

	// Scan posts
	if skipped, err := s.scanDir(contentFS, s.postsDir, idx, false, cfg.bestEffort); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			if cfg.bestEffort {
				idx.scanErrors = append(idx.scanErrors, fmt.Errorf("scanning posts: %w", err))
			} else {
				return nil, fmt.Errorf("scanning posts: %w", err)
			}
		}
	} else {
		errCount += skipped
	}

	// Scan pages
	if skipped, err := s.scanDir(contentFS, s.pagesDir, idx, true, cfg.bestEffort); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			if cfg.bestEffort {
				idx.scanErrors = append(idx.scanErrors, fmt.Errorf("scanning pages: %w", err))
			} else {
				return nil, fmt.Errorf("scanning pages: %w", err)
			}
		}
	} else {
		errCount += skipped
	}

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
			tag = strings.ToLower(strings.TrimSpace(tag))
			if tag != "" {
				idx.ByTag[tag] = append(idx.ByTag[tag], post)
			}
		}
		idx.ByYear[post.Date.Year()] = append(idx.ByYear[post.Date.Year()], post)
	}

	s.logger.Info("content scan completed",
		"posts", len(idx.Posts),
		"pages", len(idx.Pages),
		"errors_skipped", errCount,
		"collected_errors", len(idx.scanErrors),
		"duration", time.Since(start),
	)

	return idx, nil
}

// scanDir walks a directory, logging and skipping individual file parse errors.
// Returns the count of skipped files due to errors.
// When bestEffort is true, duplicate slug errors are collected in idx.scanErrors
// instead of stopping the scan.
func (s *Scanner) scanDir(contentFS fs.FS, dir string, idx *Index, isPage, bestEffort bool) (int, error) {
	var skipped int
	err := fs.WalkDir(contentFS, dir, func(filePath string, d fs.DirEntry, err error) error {
		if err != nil {
			if bestEffort && !errors.Is(err, fs.ErrNotExist) {
				idx.scanErrors = append(idx.scanErrors, fmt.Errorf("walk error at %s: %w", filePath, err))
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(filePath, ".md") {
			return nil
		}

		data, err := readContentFile(contentFS, filePath)
		if err != nil {
			msg := "skipping file: read error"
			if errors.Is(err, errContentFileTooLarge) {
				msg = "skipping file: exceeds maximum content size"
			}
			s.logger.Warn(msg,
				"path", filePath,
				"error", err,
				"max_bytes", maxRenderSize,
			)
			skipped++
			return nil
		}

		fm, body, err := ParseFrontMatter(data)
		if err != nil {
			s.logger.Warn("skipping file: front matter parse error",
				"path", filePath,
				"error", err,
			)
			skipped++
			return nil
		}
		if fm == nil {
			return nil // no front matter, skip
		}
		if fm.Draft {
			return nil // skip drafts
		}

		if !isPage && fm.Date.IsZero() {
			s.logger.Warn("skipping file: post missing required date",
				"path", filePath,
			)
			skipped++
			return nil
		}

		// Render markdown
		rendered, err := s.renderer.Render(body)
		if err != nil {
			s.logger.Warn("skipping file: render error",
				"path", filePath,
				"error", err,
			)
			skipped++
			return nil
		}

		// Build slug from front matter or filename
		slug := fm.Slug
		if slug == "" {
			slug = slugFromPath(filePath)
			if strings.Contains(slug, "/") || strings.Contains(slug, "\\") || strings.Contains(slug, "..") || strings.Contains(slug, "\x00") || strings.ContainsAny(slug, " \t") {
				s.logger.Warn("skipping file: invalid generated slug",
					"path", filePath,
					"slug", slug,
				)
				skipped++
				return nil
			}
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
					skipped++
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
					skipped++
					return nil
				}
				return dupeErr
			}
			idx.Posts = append(idx.Posts, post)
			idx.BySlug[slug] = post
		}

		return nil
	})
	return skipped, err
}

// errContentFileTooLarge is returned by readContentFile when a content file
// exceeds maxRenderSize. It is distinguishable so the scan can report the size
// refusal separately from an I/O error.
var errContentFileTooLarge = errors.New("content file exceeds maximum size")

// readContentFile reads a markdown file without ever buffering more than
// maxRenderSize bytes, no matter what the content repository contains.
//
// The size is checked from file metadata first, so an oversized file is
// rejected without being read or allocated: a committed 5 GB post costs a
// single stat on every scan/reload instead of an OOM. The read is additionally
// bounded (io.LimitReader over max+1 bytes) because metadata is not
// authoritative on every fs.FS and the file can grow between Stat and Read.
func readContentFile(contentFS fs.FS, p string) ([]byte, error) {
	info, err := fs.Stat(contentFS, p)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxRenderSize {
		return nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", errContentFileTooLarge, p, info.Size(), maxRenderSize)
	}

	f, err := contentFS.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxRenderSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRenderSize {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", errContentFileTooLarge, p, maxRenderSize)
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
