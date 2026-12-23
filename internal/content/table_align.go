package content

import (
	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// tableAlignClasses replaces the alignment goldmark would render as an inline
// style attribute with a CSS class.
//
// goldmark's GFM table renderer writes style="text-align:center" on every
// aligned cell. BlogFlow sends style-src 'self' with no 'unsafe-inline', so a
// browser blocks that attribute and every column of a table with alignment
// markers silently left-aligns, logging one violation per cell. A class needs no
// exception: it is ordinary markup, and the stylesheet that gives it meaning is
// served from /static/css/main.css.
//
// The transformer runs after the table extension built its nodes and before the
// renderer walks them. Clearing Alignment is what stops the style attribute:
// goldmark only writes one when Alignment is not AlignNone. The class name is
// derived from the same alignment value, so the two cannot drift.
type tableAlignClasses struct{}

func (t *tableAlignClasses) Transform(doc *ast.Document, _ text.Reader, _ parser.Context) {
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		cell, ok := n.(*extast.TableCell)
		if !ok || cell.Alignment == extast.AlignNone {
			return ast.WalkContinue, nil
		}
		cell.SetAttributeString("class", []byte(alignClass(cell.Alignment)))
		// Render no inline style. The class carries the alignment now.
		cell.Alignment = extast.AlignNone
		return ast.WalkContinue, nil
	})
}

// alignClass maps a goldmark alignment to its class name. The names are part of
// the theme contract: a theme with its own stylesheet defines them.
func alignClass(a extast.Alignment) string {
	switch a {
	case extast.AlignLeft:
		return "cell-align-left"
	case extast.AlignCenter:
		return "cell-align-center"
	case extast.AlignRight:
		return "cell-align-right"
	default:
		return "cell-align-left"
	}
}
