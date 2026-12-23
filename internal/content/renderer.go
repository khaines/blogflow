package content

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
)

const (
	maxRenderSize = 10 * 1024 * 1024 // 10 MB
)

// errRenderInputTooLarge is returned by Render and RenderTo when the markdown
// body alone exceeds maxRenderSize. It is a sentinel so the scanner can report
// the same skip reason (size) for a body that is too large as for a file that is
// too large, which are different checks on different units.
var errRenderInputTooLarge = errors.New("content: input exceeds maximum render size")

// Option configures the renderer.
type Option func(*rendererOptions)

type rendererOptions struct {
	unsafeHTML bool
	hardWraps  bool
}

// WithUnsafeHTML allows raw HTML in markdown input.
// WARNING: Enabling this on user-submitted content allows stored XSS.
// Only use for content fully controlled by site operators.
func WithUnsafeHTML() Option {
	return func(o *rendererOptions) { o.unsafeHTML = true }
}

// WithHardWraps converts newlines in markdown to <br> tags.
func WithHardWraps() Option {
	return func(o *rendererOptions) { o.hardWraps = true }
}

// Renderer converts Markdown content to HTML using goldmark.
type Renderer struct {
	md goldmark.Markdown
}

// NewRenderer creates a new markdown renderer with GFM extensions.
// By default, raw HTML in markdown is stripped (secure mode).
// Use WithUnsafeHTML() to allow raw HTML for trusted content.
func NewRenderer(opts ...Option) *Renderer {
	o := &rendererOptions{}
	for _, fn := range opts {
		fn(o)
	}

	var rendererOpts []renderer.Option
	if o.unsafeHTML {
		rendererOpts = append(rendererOpts, html.WithUnsafe())
	}
	if o.hardWraps {
		rendererOpts = append(rendererOpts, html.WithHardWraps())
	}

	md := goldmark.New(
		goldmark.WithExtensions(
			extension.GFM,
			extension.Footnote,
			extension.Typographer,
			highlighting.NewHighlighting(
				highlighting.WithFormatOptions(
					chromahtml.WithClasses(true),
				),
			),
		),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
			parser.WithASTTransformers(
				util.Prioritized(&linkSanitizer{}, 0),
				util.Prioritized(&tableAlignClasses{}, 100),
			),
		),
		goldmark.WithRendererOptions(rendererOpts...),
	)

	return &Renderer{md: md}
}

// Render converts markdown bytes to HTML bytes.
func (r *Renderer) Render(src []byte) ([]byte, error) {
	out, _, err := r.render(src)
	return out, err
}

// render converts markdown bytes to HTML and reports how many link or image
// destinations the sanitizer blocked in this document.
//
// The count travels on a parser context created per call: the sanitizer is
// shared by every render, and a field on it would leak one document's count into
// the next. The context key is a package var, never reassigned.
func (r *Renderer) render(src []byte) ([]byte, int, error) {
	if len(src) > maxRenderSize {
		return nil, 0, fmt.Errorf("%w: %d bytes (limit %d)", errRenderInputTooLarge, len(src), maxRenderSize)
	}
	var buf bytes.Buffer
	pc := parser.NewContext()
	if err := r.md.Convert(src, &buf, parser.WithContext(pc)); err != nil {
		return nil, 0, err
	}
	blocked, _ := pc.Get(blockedCountKey).(int)
	return buf.Bytes(), blocked, nil
}

// RenderString converts a markdown string to an HTML string.
func (r *Renderer) RenderString(src string) (string, error) {
	data, err := r.Render([]byte(src))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// RenderTo writes rendered HTML to the given writer.
func (r *Renderer) RenderTo(w io.Writer, src []byte) error {
	if w == nil {
		return fmt.Errorf("content: writer must not be nil")
	}
	if len(src) > maxRenderSize {
		return fmt.Errorf("%w: %d bytes (limit %d)", errRenderInputTooLarge, len(src), maxRenderSize)
	}
	return r.md.Convert(src, w)
}
