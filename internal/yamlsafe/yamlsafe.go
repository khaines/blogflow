// Package yamlsafe parses YAML that could otherwise end the process: yaml.v3 can
// panic, and its time and memory can grow much faster than its input. The pair
// check for duplicate keys grows with the square of the number of keys, and an
// alias or a %TAG prefix repeats work and text that the input holds only once.
package yamlsafe

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"gopkg.in/yaml.v3"
)

// budget bounds the duplicate check of one document. A pair of keys in a mapping
// costs 1, and a pair of equal keys costs perRepeat plus the key's length more,
// for the error text that yaml.v3 builds for it. So one mapping holds up to 1,414
// different keys, or 174 copies of a one-letter key.
const (
	budget    = 1_000_000
	perRepeat = 64
)

var (
	// ErrPanic stands for a panic of yaml.v3.
	ErrPanic = errors.New("yaml.v3 panicked")
	// ErrTooCostly refuses a document whose keys pass the budget.
	ErrTooCostly = errors.New("yaml: too many or repeated keys")
	// ErrTagDirective refuses a document with a %TAG directive.
	ErrTagDirective = errors.New("yaml: %TAG directive")
)

// AliasError refuses a document that uses an alias.
type AliasError struct{ Line int }

func (e *AliasError) Error() string { return fmt.Sprintf("yaml: line %d: alias", e.Line) }

// tagDirective matches a %TAG directive that could take effect: yaml.v3 applies
// one only before a "---". The text is not split into lines, because yaml.v3 also
// ends a line at characters such as U+2028.
var tagDirective = regexp.MustCompile(`(?s)%TAG[ \t]+!.*---`)

// Guard runs one yaml.v3 call and turns a panic into ErrPanic. The recovered
// value can hold file text, so it is dropped.
func Guard(decode func() error) (err error) {
	defer func() {
		if recover() != nil {
			err = ErrPanic
		}
	}()
	return decode()
}

// Parse parses the first document of data and refuses what would be costly to
// decode. The node is returned without an error, and with ErrTooCostly, so that
// the caller can still name the repeated keys.
//
// The parse runs ahead far enough to raise a scanner error inside a second
// document — a tab as its first word fails here — but a lexically valid second
// document is not parsed at all; the config loader reads it on its own.
func Parse(data []byte) (*yaml.Node, error) {
	// Without its zero bytes, UTF-16 text reads like ASCII.
	if tagDirective.Match(bytes.ReplaceAll(data, []byte{0}, nil)) {
		return nil, ErrTagDirective
	}
	var doc yaml.Node
	if err := Guard(func() error { return yaml.Unmarshal(data, &doc) }); err != nil {
		return nil, err
	}
	cost := 0
	if err := walk(&doc, &cost); err != nil {
		if errors.Is(err, ErrTooCostly) {
			return &doc, err
		}
		return nil, err
	}
	return &doc, nil
}

// walk visits each node once and follows no alias. It adds to cost what the
// duplicate check of yaml.v3 does for each mapping.
func walk(n *yaml.Node, cost *int) error {
	if n.Kind == yaml.AliasNode {
		return &AliasError{Line: n.Line}
	}
	if n.Kind == yaml.MappingNode {
		type key struct {
			kind  yaml.Kind
			value string
		}
		seen := make(map[key]int)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			id := key{k.Kind, k.Value} // yaml.v3's own test for a duplicate
			*cost += i/2 + seen[id]*(perRepeat+len(k.Value))
			seen[id]++
			if *cost > budget {
				return ErrTooCostly
			}
		}
	}
	for _, child := range n.Content {
		if err := walk(child, cost); err != nil {
			return err
		}
	}
	return nil
}

var lineError = regexp.MustCompile(`^yaml: line (\d+): `)

// SyntaxLine returns the line, counted from 1, that a parser error names.
func SyntaxLine(err error) (int, bool) {
	msg := err.Error()
	m := lineError.FindStringSubmatch(msg)
	if m == nil {
		return 0, false
	}
	line, convErr := strconv.Atoi(m[1])
	if convErr != nil {
		return 0, false
	}
	// yaml.v3 counts the lines of its parser errors (parserc.go) from 0.
	// The one text left out, about <stream-start>: no input can cause it.
	switch msg[len(m[0]):] {
	case "did not find expected key", "did not find expected node content",
		"did not find expected '-' indicator",
		"did not find expected ',' or ']'", "did not find expected ',' or '}'",
		"did not find expected <document start>", "found undefined tag handle",
		"found duplicate %YAML directive", "found duplicate %TAG directive",
		"found incompatible YAML document":
		line++
	}
	return line, true
}
