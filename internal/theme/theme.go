// Package theme loads Go html/templates from the overlay FS and renders
// blog pages. Base template and partials are shared; page templates are
// cloned per request so their {{define}} blocks don't collide.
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

	"github.com/khaines/blogflow/internal/urlpath"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"golang.org/x/text/unicode/norm"
)

// Engine loads and caches templates from the overlay FS.
type Engine struct {
	fs    fs.FS
	base  atomic.Pointer[template.Template] // base.html + partials
	pages atomic.Pointer[map[string]string] // page template sources keyed by path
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
// Each page template is cloned+parsed per request so defines don't collide.
// The context allows callers to cancel long-running renders.
func (e *Engine) Render(ctx context.Context, w io.Writer, name string, data any) error {
	tracer := otel.Tracer("github.com/khaines/blogflow/theme")
	ctx, span := tracer.Start(ctx, "theme.Render")
	defer span.End()
	span.SetAttributes(attribute.String("theme.template_name", name))

	pages := *e.pages.Load()
	src, ok := pages[name]
	if !ok {
		err := fmt.Errorf("theme: template %q not found", name)
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
		return err
	}

	clone, err := e.base.Load().Clone()
	if err != nil {
		err = fmt.Errorf("theme: clone: %w", err)
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
		return err
	}
	if _, err := clone.Parse(src); err != nil {
		err = fmt.Errorf("theme: parse page %s: %w", name, err)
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
	if err := clone.ExecuteTemplate(&buf, "templates/base.html", data); err != nil {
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
	pages := make(map[string]string)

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
		// Page templates (list, post, page, 404) are stored separately
		// and cloned+parsed per request so their defines don't collide.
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
			pages[path] = src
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
