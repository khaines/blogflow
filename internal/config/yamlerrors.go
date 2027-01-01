package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/khaines/blogflow/internal/yamlsafe"
	"gopkg.in/yaml.v3"
)

// decodeSiteYAML decodes data into cfg. The decode is the only judge of what
// yamlsafe.Parse accepts. No error text holds a key or a value of the file:
// yaml.v3 quotes both, so none of its texts is printed or wrapped.
func decodeSiteYAML(data []byte, cfg *Config) error {
	// The node is not kept: the decode builds its own tree, and two use too much memory.
	if _, err := yamlsafe.Parse(data); err != nil {
		return siteError(parseProblem(err))
	}
	if len(data) > maxExplainedSize {
		// Free the checked tree first: with both in memory, some 1 MB files that
		// one tree can hold end the process at 200 MiB.
		runtime.GC()
	}
	err := yamlsafe.Guard(func() error {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(cfg); err != nil {
			return err
		}
		return checkForSecondDocument(dec)
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, io.EOF):
		// The file holds no document at all, as a file of only comments does:
		// the defaults apply, as they do for an empty file.
		return nil
	}
	// The second-document refusal is handled before the size and explanation
	// fallbacks below: it is complete on its own, and a file above 64 KiB is
	// refused the same way.
	var second *secondDocumentError
	if errors.As(err, &second) {
		return second
	}
	switch {
	case len(data) > maxExplainedSize:
		return siteError("cannot be read. BlogFlow names the line only in a file up to 64 KiB: look for an unknown key, a key used twice, a value of the wrong kind, or text pasted in by mistake")
	}
	doc, _ := yamlsafe.Parse(data) // passed above
	return siteError(explainSettings(doc))
}

// secondDocumentError refuses a document after the first that sets any value.
// The error text never holds a key or a value of the file, and never wraps the
// error of the second document: a parse error of that document can quote its
// text, such as an undefined alias.
type secondDocumentError struct {
	// Line is the line the second document starts at, or 0 when the line is
	// not known: the remainder of the file then cannot be parsed at all, or
	// the decoder gave no line.
	Line int
}

func (e *secondDocumentError) Error() string {
	const prefix = "parsing site.yaml: "
	const tail = "is not read: BlogFlow reads only the first document of site.yaml; remove everything after the first document"
	if e.Line > 0 {
		return prefix + fmt.Sprintf("line %d: a second document starts here and %s", e.Line, tail)
	}
	return prefix + "a second document (a second --- line) follows the first and " + tail
}

// checkForSecondDocument refuses a document after the first that sets any
// value. A document that is empty — "---" alone, or "~" — is not a second
// document: it holds no setting, and a trailing "---" is a common shape.
// The later documents are read until one that sets a value is found or the
// stream ends.
//
// Each later document is decoded into a *yaml.Node only, never into typed
// values, so nothing in it is checked for repeated keys: the tree is bounded
// by the 1 MB size limit of the whole file and gets no budget of its own.
func checkForSecondDocument(dec *yaml.Decoder) error {
	for {
		var extra yaml.Node
		err := dec.Decode(&extra)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			// The remainder after the first document cannot be parsed. It is
			// still a second document, and the error is never quoted: it can
			// hold the file's text.
			return &secondDocumentError{}
		}
		if !isNullDocument(&extra) {
			return &secondDocumentError{Line: extra.Line}
		}
	}
}

// isNullDocument reports whether a document holds no value: it holds no
// content, or a single content node tagged !!null.
func isNullDocument(doc *yaml.Node) bool {
	return len(doc.Content) == 0 ||
		(len(doc.Content) == 1 && doc.Content[0].ShortTag() == "!!null")
}

// maxExplainedSize bounds the second parse and the decodes that explain a
// failure: for a large file they need far more memory than loading a valid one.
const maxExplainedSize = 64 << 10

func siteError(problem string) error { return errors.New("parsing site.yaml: " + problem) }

const (
	unreadable = "cannot be read: if a key is written as << or a tag starts with !, remove it"
	syntaxHint = "look for a missing quote or bracket, wrong indentation, a tab, or a value that needs quotes because it contains a colon followed by a space"
)

// parseProblem restates an error of yamlsafe.Parse.
func parseProblem(err error) string {
	var alias *yamlsafe.AliasError
	switch {
	case errors.As(err, &alias):
		return fmt.Sprintf("line %d: YAML aliases (*name) are not allowed: write the value out in full", alias.Line)
	case errors.Is(err, yamlsafe.ErrTagDirective):
		return "a %TAG directive is not allowed: remove it"
	case errors.Is(err, yamlsafe.ErrTooCostly):
		return "too many keys, or one key too many times: keep only the settings of BlogFlow, each one once"
	case errors.Is(err, yamlsafe.ErrPanic):
		return unreadable
	case strings.HasPrefix(err.Error(), "yaml: unknown anchor"):
		return "a value starts with *, which YAML reads as a reference to an anchor that does not exist: put quotes around the value"
	}
	if line, ok := yamlsafe.SyntaxLine(err); ok {
		return fmt.Sprintf("not valid YAML near line %d (the cause can be above or below it): %s", line, syntaxHint)
	}
	return "not valid YAML: look in line 1 first for a missing quote or bracket, a tab, or a value that needs quotes because it contains a colon followed by a space; if line 1 is correct, save the file as UTF-8 without control characters"
}

const maxSettingProblems = 5

// explainSettings says which settings of a parsed site.yaml cannot be decoded.
func explainSettings(doc *yaml.Node) string {
	var problems []string
	if len(doc.Content) == 1 {
		checkSetting(doc.Content[0], reflect.TypeFor[Config](), "", &problems)
	}
	if len(problems) == 0 {
		return unreadable
	}
	if more := len(problems) - maxSettingProblems; more > 0 {
		problems = append(problems[:maxSettingProblems], fmt.Sprintf("and %d more", more))
	}
	return strings.Join(problems, "; ")
}

// checkSetting adds the problems of the node that is decoded into t. path is the
// name of the setting, built from the yaml tags of Config only.
func checkSetting(n *yaml.Node, t reflect.Type, path string, problems *[]string) {
	add := func(line int, format string, args ...any) {
		*problems = append(*problems, fmt.Sprintf("line %d: ", line)+fmt.Sprintf(format, args...))
	}
	if t.Kind() != reflect.Struct {
		if !decodes(n, t) {
			// For a list, name the line of the first item that is wrong.
			line := n.Line
			if t.Kind() == reflect.Slice && n.Kind == yaml.SequenceNode {
				if i := slices.IndexFunc(n.Content, func(item *yaml.Node) bool { return !decodes(item, t.Elem()) }); i >= 0 {
					line = n.Content[i].Line
				}
			}
			add(line, "%s %s", path, settingRule(t))
		}
		return
	}
	switch {
	case n.ShortTag() == "!!null":
		return
	case n.Kind != yaml.MappingNode && path == "":
		add(n.Line, "the file must contain sections such as site: and server:, with their settings indented below them")
		return
	case n.Kind != yaml.MappingNode:
		add(n.Line, "%s must be a section: put its settings on the lines below it, indented", path)
		return
	}
	type key struct {
		kind  yaml.Kind
		value string
	}
	firstLine := make(map[key]int)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			add(k.Line, "a key must be a plain name, not a list, a section or a {{ }} placeholder that was not filled in")
			continue
		}
		if first, ok := firstLine[key{k.Kind, k.Value}]; ok {
			add(k.Line, "this key is already used in line %d: keep one of them", first)
			continue
		}
		firstLine[key{k.Kind, k.Value}] = k.Line
		// Problems inside a merged value are not explained; if nothing else is wrong,
		// the error is unreadable.
		// yaml.v3 skips a null key.
		if (k.Value == "<<" && k.ShortTag() == "!!merge") || k.ShortTag() == "!!null" {
			continue
		}
		if field, name, ok := settingField(t, k.Value); ok {
			checkSetting(v, field, strings.TrimPrefix(path+"."+name, "."), problems)
			continue
		}
		where := "at the top level"
		if path != "" {
			where = "under " + path
		}
		add(k.Line, "unknown key %s: check its spelling and indentation, or remove it if this version of BlogFlow does not have it", where)
	}
}

// settingField returns the type and yaml name of the field of t that key names.
func settingField(t reflect.Type, key string) (reflect.Type, string, bool) {
	for i := range t.NumField() {
		f := t.Field(i)
		if name, _, _ := strings.Cut(f.Tag.Get("yaml"), ","); name != "-" && name == key {
			return f.Type, name, true
		}
	}
	return nil, "", false
}

// decodes reports whether yaml.v3 can decode this one node into a t.
func decodes(n *yaml.Node, t reflect.Type) bool {
	return yamlsafe.Guard(func() error { return n.Decode(reflect.New(t).Interface()) }) == nil
}

// settingRule says what a value of this type must be, or "" for a type that no
// setting had when this was written.
func settingRule(t reflect.Type) string {
	switch {
	case t == reflect.TypeFor[time.Duration]():
		return "must be a duration with a unit, such as 5s"
	case t.Kind() == reflect.Int || t.Kind() == reflect.Int64:
		return "must be a whole number, without quotes"
	case t.Kind() == reflect.Bool:
		return "must be true or false, without quotes"
	case t.Kind() == reflect.String:
		return "must be a single text: write it in quotes, on the same line as the setting"
	case t == reflect.TypeFor[[]string]():
		return "must be a list of text values, such as [one, two]"
	}
	return ""
}
