// Package theme loads Go html/templates from the overlay FS and renders
// blog pages. Base template and partials are shared; each page template is
// cloned onto the base set once at load time so its {{define}} blocks don't
// collide, and the parsed result is executed directly per request.
package theme

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"golang.org/x/text/unicode/norm"
)

// Engine loads and caches templates from the overlay FS.
type Engine struct {
	fs   fs.FS
	base atomic.Pointer[template.Template] // base.html + partials
	// pages holds one fully parsed template set per page template path: the
	// shared base set cloned, with that page template's sources parsed on top.
	// Parsed once at load time and only ever executed afterwards, so renders
	// do not clone or re-parse (html/template execution is safe for concurrent
	// use as long as the set is not modified).
	pages atomic.Pointer[map[string]*template.Template]
	funcs template.FuncMap
}

// NewEngine creates a theme engine that reads templates from the given fs.FS.
func NewEngine(fsys fs.FS) (*Engine, error) {
	e := &Engine{
		fs:    fsys,
		funcs: defaultFuncMap(),
	}
	if err := e.loadTemplates(); err != nil {
		return nil, err
	}
	return e, nil
}

// Render renders a page using base.html with the named page template's
// block overrides ({{define "content"}}, {{define "title"}}, etc.).
// The page template set is parsed once at load time; renders only execute it.
// The context allows callers to cancel long-running renders.
func (e *Engine) Render(ctx context.Context, w io.Writer, name string, data any) error {
	tracer := otel.Tracer("github.com/khaines/blogflow/theme")
	ctx, span := tracer.Start(ctx, "theme.Render")
	defer span.End()
	span.SetAttributes(attribute.String("theme.template_name", name))

	pages := *e.pages.Load()
	page, ok := pages[name]
	if !ok {
		err := fmt.Errorf("theme: template %q not found", name)
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
		return err
	}

	// Check for cancellation before expensive template execution.
	select {
	case <-ctx.Done():
		err := ctx.Err()
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
		return err
	default:
	}

	var buf bytes.Buffer
	if err := page.ExecuteTemplate(&buf, "templates/base.html", data); err != nil {
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
		return err
	}
	_, writeErr := buf.WriteTo(w)
	if writeErr != nil {
		span.SetStatus(codes.Error, writeErr.Error())
		span.RecordError(writeErr)
	}
	return writeErr
}

// RenderToString renders a named template to a string.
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

	err := fs.WalkDir(e.fs, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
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
	})
	if err != nil {
		return fmt.Errorf("loading templates: %w", err)
	}

	// Validate base.html exists — all page renders depend on it.
	if base.Lookup("templates/base.html") == nil {
		return fmt.Errorf("loading templates: templates/base.html not found (required)")
	}

	// Parse each page template once, onto its own clone of the completed base
	// set. Built fully before publishing so a reload either swaps in a
	// complete, valid template set or leaves the previous one untouched.
	pages := make(map[string]*template.Template, len(pageSources))
	for path, src := range pageSources {
		page, cloneErr := base.Clone()
		if cloneErr != nil {
			return fmt.Errorf("cloning base for template %s: %w", path, cloneErr)
		}
		if _, parseErr := page.Parse(src); parseErr != nil {
			return fmt.Errorf("parsing template %s: %w", path, parseErr)
		}
		pages[path] = page
	}

	e.base.Store(base)
	e.pages.Store(&pages)
	return nil
}

// defaultFuncMap returns the standard template functions.
func defaultFuncMap() template.FuncMap {
	return template.FuncMap{
		"formatDate": func(t time.Time, layout string) string {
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
		"add":    func(a, b int) int { return a + b },
		"sub":    func(a, b int) int { return a - b },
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
