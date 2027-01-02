// Package theme loads Go html/templates from the overlay FS and renders
// blog pages. Base template and partials are shared; each page template is
// cloned onto the base set once at load time so its {{define}} blocks don't
// collide, and the parsed result is executed directly per request.
package theme

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/khaines/blogflow/internal/urlpath"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/text/unicode/norm"
)

// pageTemplate is one page template's parsed set, or the error that parsing it
// produced. A page template that does not compile is recorded rather than
// rejected: the rest of the site keeps serving and only the routes that use that
// template fail, which is what a stray or half-saved file did before templates
// were parsed at load time.
type pageTemplate struct {
	tmpl *template.Template
	err  error
}

// Engine loads and caches templates from the overlay FS.
type Engine struct {
	fs fs.FS
	// pages holds one entry per page template path: the shared base set cloned,
	// with that page template's sources parsed on top, or the parse error when
	// that failed. It is the only published state of the engine; it is parsed
	// once at load time and only ever executed afterwards, so renders do not
	// clone or re-parse (html/template execution is safe for concurrent use as
	// long as the set is not modified).
	pages atomic.Pointer[map[string]pageTemplate]
	// dateLayout, when set, answers the layout displayDate formats with. It is
	// read at render time, never cached, and never swapped on a config reload.
	dateLayout func() string
	funcs      template.FuncMap
}

// defaultDateLayout is the layout displayDate falls back to when no layout
// source is set or the source answers empty. It is a plain literal, kept equal
// to config.Default().Content.DateFormat by TestDisplayDate_FallbackMatchesConfigDefault.
const defaultDateLayout = "January 2, 2006"

// EngineOption configures an Engine at construction. The engine is immutable
// afterwards; an option that needs a changing value takes a getter.
type EngineOption func(*Engine)

// WithDateLayout sets the source of the layout displayDate uses. The getter is
// read at render time, not at construction, so a config reload that changes
// content.date_format applies to the next render without a template re-parse
// (html/template binds the func map at parse time, so swapping the map is not
// an option). An engine without this option falls back to defaultDateLayout.
func WithDateLayout(get func() string) EngineOption {
	return func(e *Engine) { e.dateLayout = get }
}

// NewEngine creates a theme engine that reads templates from the given fs.FS.
func NewEngine(fsys fs.FS, opts ...EngineOption) (*Engine, error) {
	e := &Engine{
		fs: fsys,
	}
	for _, opt := range opts {
		opt(e)
	}
	e.funcs = defaultFuncMap(e.dateLayout)
	if err := e.loadTemplates(); err != nil {
		return nil, err
	}
	return e, nil
}

// Render renders a page using base.html with the named page template's
// block overrides ({{define "content"}}, {{define "title"}}, etc.).
// The page template set is parsed once at load time; renders only execute it.
// The context allows callers to cancel long-running renders.
//
// The template writes straight into w, so a request holds one copy of the
// page rather than two. The contract that comes with it: on a mid-render
// failure w may already hold partial output. A caller that must send nothing
// on failure, or that must read the whole page before writing a header,
// passes a buffer — renderTemplate and renderSearch both do, so a failed
// render answers 500 without partial content and the Content-Security-Policy
// header can still be decided from the finished page.
//
// HEAD requests are answered by CheckTemplate, which cannot see an execution
// failure: a template that parses but fails at execution still answers the
// success status on HEAD.
func (e *Engine) Render(ctx context.Context, w io.Writer, name string, data any) error {
	tracer := otel.Tracer("github.com/khaines/blogflow/theme")
	ctx, span := tracer.Start(ctx, "theme.Render")
	defer span.End()
	span.SetAttributes(attribute.String("theme.template_name", name))
	// No error text on the span: it can quote a page-data value, and the export filter
	// covers neither status text nor events. The five texts are what operators search for.

	page, err := e.pageForRender(ctx, span, name)
	if err != nil {
		return err
	}

	rec := &writeErrorRecorder{w: w}
	execErr := page.ExecuteTemplate(rec, "templates/base.html", data)
	// The recorded write error is checked first, whether or not
	// ExecuteTemplate returned an error: it is the error the caller's writer
	// produced, and the guard holds even if a future Go version stops
	// returning a write error from ExecuteTemplate.
	if rec.err != nil {
		span.SetStatus(codes.Error, "response write failed")
		return rec.err
	}
	if execErr != nil {
		span.SetStatus(codes.Error, "template execution failed")
		return execErr
	}
	return nil
}

// CheckTemplate reports whether the named page template can be executed: it
// exists, it parsed at load time, and ctx has not been cancelled. It executes
// nothing, so it costs no page memory. renderTemplate and renderSearch use it
// for HEAD requests, which carry no body and answer 500 for a missing or
// broken template exactly as GET does. A template that parses but fails at
// execution is not caught here: that failure is only known while building the
// page, so HEAD still answers the success status for it.
func (e *Engine) CheckTemplate(ctx context.Context, name string) error {
	tracer := otel.Tracer("github.com/khaines/blogflow/theme")
	ctx, span := tracer.Start(ctx, "theme.CheckTemplate")
	defer span.End()
	span.SetAttributes(attribute.String("theme.template_name", name))
	_, err := e.pageForRender(ctx, span, name)
	return err
}

// pageForRender resolves the parsed page template for name and applies the
// checks that must run before execution: the template exists, it parsed at
// load time, and ctx is not cancelled. It is the one home of those checks,
// shared by Render and CheckTemplate, so the span status texts stay one.
func (e *Engine) pageForRender(ctx context.Context, span trace.Span, name string) (*template.Template, error) {
	pages := *e.pages.Load()
	entry, ok := pages[name]
	if !ok {
		err := fmt.Errorf("theme: template %q not found", name)
		span.SetStatus(codes.Error, "template not found")
		return nil, err
	}
	// A page template that did not compile answers on its own route with the
	// parse error, exactly as it did when parsing happened per request.
	if entry.err != nil {
		span.SetStatus(codes.Error, "template parse failed")
		return nil, entry.err
	}
	// Check for cancellation before expensive template execution.
	select {
	case <-ctx.Done():
		span.SetStatus(codes.Error, "render cancelled")
		return nil, ctx.Err()
	default:
	}
	return entry.tmpl, nil
}

// writeErrorRecorder records the first write error of a Render so the span
// can tell a write failure from a template execution failure. It never
// swallows an error and never returns nil for a failed write: a swallowed
// write error would let a caller report success over a truncated body. One
// recorder per Render, never shared.
type writeErrorRecorder struct {
	w   io.Writer
	err error
}

func (r *writeErrorRecorder) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	if err != nil && r.err == nil {
		r.err = err
	}
	return n, err
}

// RenderToString renders a named template to a string. Like Render, a
// mid-render failure may leave partial output in the builder; the string is
// returned only when the render succeeded.
func (e *Engine) RenderToString(ctx context.Context, name string, data any) (string, error) {
	var b strings.Builder
	if err := e.Render(ctx, &b, name, data); err != nil {
		return "", err
	}
	return b.String(), nil
}

// Reload re-reads all templates from the filesystem.
func (e *Engine) Reload() error {
	return e.loadTemplates()
}

func (e *Engine) loadTemplates() error {
	base := template.New("").Funcs(e.funcs)
	pageSources := make(map[string]string)

	var load fs.WalkDirFunc
	load = func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		// WalkDir does not enter a linked directory, so it is walked here. Kubernetes
		// replaces its ..data links while a mount changes; what they hold is read anyway.
		if d.Type()&fs.ModeSymlink != 0 && !strings.HasPrefix(d.Name(), "..") {
			info, statErr := fs.Stat(e.fs, path)
			if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
				return fmt.Errorf("following link: %w", statErr)
			}
			if statErr == nil && info.IsDir() {
				return fs.WalkDir(e.fs, path, load)
			}
		}
		if !strings.HasSuffix(path, ".html") {
			return nil
		}

		data, readErr := fs.ReadFile(e.fs, path)
		if readErr != nil {
			return fmt.Errorf("reading template %s: %w", path, readErr)
		}

		src := string(data)

		// Base template and partials go into the shared base set.
		// Page templates (list, post, page, 404) are collected and parsed
		// once below, each onto its own clone of the completed base set, so
		// their defines don't collide.
		//
		// Convention: partials may use {{define "name"}} blocks to export
		// a short alias (e.g., {{define "post-meta"}}). Without a define
		// block, the partial is registered under its full WalkDir path
		// (e.g., "templates/partials/header.html"). Both patterns work.
		if strings.Contains(path, "partials/") || path == "templates/base.html" {
			if _, parseErr := base.New(path).Parse(src); parseErr != nil {
				return fmt.Errorf("parsing template %s: %w", path, parseErr)
			}
		} else {
			pageSources[path] = src
		}

		return nil
	}
	err := fs.WalkDir(e.fs, "templates", load)
	if err != nil {
		return fmt.Errorf("loading templates: %w", err)
	}

	// Validate base.html exists — all page renders depend on it.
	if base.Lookup("templates/base.html") == nil {
		return fmt.Errorf("loading templates: templates/base.html not found (required)")
	}

	// Parse each page template once, onto its own clone of the completed base
	// set. Built fully before publishing so a reload either swaps in a
	// complete template set or leaves the previous one untouched.
	//
	// A page template that does not compile does not stop the others: it is
	// recorded with its error, logged once per load, and answers 500 on its own
	// route. A stray or half-saved page template therefore cannot stop BlogFlow
	// from starting or abort a reload; the pages that use it answer 500, as
	// before. A broken file in partials/, a file that cannot be read, or a link
	// that cannot be followed still can.
	pages := make(map[string]pageTemplate, len(pageSources))
	for path, src := range pageSources {
		page, cloneErr := base.Clone()
		if cloneErr != nil {
			return fmt.Errorf("cloning base for template %s: %w", path, cloneErr)
		}
		if _, parseErr := page.Parse(src); parseErr != nil {
			slog.Error("page template failed to parse", "template", path, "error", parseErr)
			pages[path] = pageTemplate{err: fmt.Errorf("theme: parse page %s: %w", path, parseErr)}
			continue
		}
		pages[path] = pageTemplate{tmpl: page}
	}

	e.pages.Store(&pages)
	return nil
}

// defaultFuncMap returns the standard template functions. The dateLayout
// source is the one WithDateLayout set, or nil.
func defaultFuncMap(dateLayout func() string) template.FuncMap {
	return template.FuncMap{
		"formatDate": func(t time.Time, layout string) string {
			return t.Format(layout)
		},
		// displayDate formats a date the way visitors see it: the layout in
		// content.date_format. It returns a plain string; html/template
		// applies the escaping its own context needs.
		"displayDate": func(t time.Time) string {
			layout := ""
			if dateLayout != nil {
				layout = dateLayout()
			}
			if layout == "" {
				layout = defaultDateLayout
			}
			return t.Format(layout)
		},
		"now": func() time.Time {
			return time.Now()
		},
		"lower": strings.ToLower,
		"upper": strings.ToUpper,
		"truncate": func(s string, n int) string {
			if n <= 0 {
				return ""
			}
			runes := []rune(s)
			if len(runes) <= n {
				return s
			}
			truncated := string(runes[:n])
			if idx := strings.LastIndex(truncated, " "); idx > 0 {
				return truncated[:idx] + "…"
			}
			return truncated + "…"
		},
		"readingTime": func(content any) int {
			words := len(strings.Fields(fmt.Sprint(content)))
			if m := words / 200; m > 0 {
				return m
			}
			return 1
		},
		"urlize": urlize,
		// Link functions. They build the URL in internal/urlpath, which is the
		// same producer the feed, the sitemap and the search results use, so a
		// template cannot disagree with them. Each returns a plain string:
		// html/template applies the escaping its own context needs.
		"postURL": func(slug string, base ...string) (string, error) {
			return linkURL(urlpath.Post, slug, base)
		},
		"pageURL": func(slug string, base ...string) (string, error) {
			return linkURL(urlpath.Page, slug, base)
		},
		"tagURL": func(tag string) string {
			return urlpath.Tag(tag)
		},
		"add": func(a, b int) int { return a + b },
		"sub": func(a, b int) int { return a - b },
		"seq": func(start, end int) ([]int, error) {
			if end-start > 10000 || end-start < 0 {
				return nil, fmt.Errorf("seq: range %d exceeds maximum 10000", end-start)
			}
			s := make([]int, 0, end-start+1)
			for i := start; i <= end; i++ {
				s = append(s, i)
			}
			return s, nil
		},
	}
}

// linkURL builds a link target for a template: the path alone, or the site's
// base URL followed by the path when the template passes it. At most one base
// URL is accepted, so a typo in a template is an error rather than a link that
// silently drops part of the address.
func linkURL(path func(string) string, slug string, base []string) (string, error) {
	switch len(base) {
	case 0:
		return path(slug), nil
	case 1:
		return urlpath.Base(base[0]) + path(slug), nil
	default:
		return "", fmt.Errorf("at most one base URL, got %d", len(base))
	}
}

// latinTranslit maps non-decomposable Latin characters to ASCII equivalents.
// NFKD handles most diacritics (é→e, ü→u) but these characters have no
// Unicode decomposition and must be transliterated explicitly.
var latinTranslit = map[rune]string{
	'ß': "ss", 'æ': "ae", 'œ': "oe",
	'ø': "o", 'đ': "d", 'ł': "l",
	'þ': "th", 'ð': "d",
}

// urlize converts a human-readable title into a URL-safe slug.
//
// It lowercases the input, decomposes Unicode characters via NFKD normalization,
// strips combining marks (diacritics) so that e.g. "é"→"e", transliterates
// non-decomposable Latin characters (ß→ss, æ→ae), and keeps non-Latin
// scripts (CJK, Arabic, etc.) intact so browsers can percent-encode them.
func urlize(s string) string {
	s = strings.ToLower(s)

	// NFKD decomposition splits characters like "é" into "e" + combining accent.
	s = norm.NFKD.String(s)

	// Transliterate Latin characters that NFKD does not decompose.
	for old, repl := range latinTranslit {
		s = strings.ReplaceAll(s, string(old), repl)
	}

	s = strings.ReplaceAll(s, " ", "-")

	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-':
			b.WriteRune(r)
		case unicode.Is(unicode.Mn, r):
			// Drop combining marks (diacritics) left over from NFKD.
		default:
			// Keep non-Latin scripts (CJK, Cyrillic, Arabic, etc.) as-is.
			if unicode.IsLetter(r) || unicode.IsNumber(r) {
				b.WriteRune(r)
			}
		}
	}

	// NFC recomposition restores Hangul Jamo sequences back into syllable blocks.
	return norm.NFC.String(b.String())
}
