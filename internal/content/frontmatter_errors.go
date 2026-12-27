package content

import (
	"errors"
	"fmt"
	"strings"

	"github.com/khaines/blogflow/internal/yamlsafe"
	"gopkg.in/yaml.v3"
)

// yaml.v3 and time.Parse quote author content in their errors, so their text is
// never printed: errors are built from constants, file lines and fieldRules names.

const (
	textRule = "must be a single text: if the value starts with [ or {, put quotes around it"
	dateRule = "must be written like 2026-03-20 or 2026-03-20T14:30:00Z, without quotes"
	listRule = "must be a list of text values, such as [docker, kubernetes]"
	intRule  = "must be a whole number, such as 5, without quotes"
)

// fieldRules says for each front matter field what its value must be.
var fieldRules = map[string]string{
	"title": textRule, "slug": textRule, "author": textRule,
	"description": textRule, "template": textRule, "image": textRule,
	"date": dateRule, "updated": dateRule, "tags": listRule, "categories": listRule,
	"reading_time": intRule, "weight": intRule,
	"draft": "must be true or false, without quotes",
}

// maxFieldProblems bounds the log line: a 64 KiB block can hold thousands.
const maxFieldProblems = 5

// describeRefusal explains why yamlsafe.Parse refused the block. doc is set only
// for a block over the budget.
func describeRefusal(doc *yaml.Node, err error) error {
	var alias *yamlsafe.AliasError
	switch {
	case errors.As(err, &alias):
		// A node line counts from the block, which starts on line 2 of the file.
		return fmt.Errorf("front matter: line %d: YAML aliases (*name) are not allowed: write the value out in full", alias.Line+1)
	case errors.Is(err, yamlsafe.ErrTagDirective):
		return errors.New("front matter: a %TAG directive is not allowed: remove it")
	case errors.Is(err, yamlsafe.ErrTooCostly):
		// Keys used twice are still named. No value of such a block is decoded.
		if problems := rootProblems(doc, false); len(problems) > 0 {
			return joinProblems(problems)
		}
		return errors.New("front matter: too many keys, or one key too many times: keep only the fields that you need")
	}
	return describeSyntaxError(err)
}

// describeYAMLError explains why the parsed block could not be decoded. It only
// explains: the decode into FrontMatter has already refused the block.
func describeYAMLError(doc *yaml.Node) error {
	if problems := rootProblems(doc, true); len(problems) > 0 {
		return joinProblems(problems)
	}
	return errors.New("front matter: cannot be read: write one field per line, such as title: My post")
}

func rootProblems(doc *yaml.Node, decodeValues bool) []string {
	if len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		return fieldProblems(doc.Content[0].Content, decodeValues)
	}
	return nil
}

func joinProblems(problems []string) error {
	if more := len(problems) - maxFieldProblems; more > 0 {
		problems = append(problems[:maxFieldProblems], fmt.Sprintf("and %d more", more))
	}
	return errors.New("front matter: " + strings.Join(problems, "; "))
}

// fieldProblems reports, in the order of the file, the keys used twice and, with
// decodeValues, the fields whose value cannot be decoded. pairs is the content of
// a mapping node.
func fieldProblems(pairs []*yaml.Node, decodeValues bool) []string {
	type key struct {
		kind  yaml.Kind
		value string
	}
	var problems []string // already in line order
	firstLine := make(map[key]int)
	for i := 0; i+1 < len(pairs); i += 2 {
		k := pairs[i]
		// A node line counts from the block, which starts on line 2 of the file.
		line := k.Line + 1
		var rule string
		var known bool
		if k.Kind == yaml.ScalarNode {
			rule, known = fieldRules[k.Value]
		}
		id := key{k.Kind, k.Value} // yaml's own test for a duplicate
		if first, ok := firstLine[id]; ok {
			if known {
				problems = append(problems, fmt.Sprintf("line %d: %s is already set in line %d: keep one of them", line, k.Value, first))
			} else {
				problems = append(problems, fmt.Sprintf("line %d: this key is already used in line %d: keep one of them", line, first))
			}
			continue
		}
		firstLine[id] = line
		if !known || !decodeValues {
			continue
		}
		// Each field is decoded once, alone, into the type the struct gives it.
		var fm FrontMatter
		one := yaml.Node{Kind: yaml.MappingNode, Content: pairs[i : i+2]}
		if yamlsafe.Guard(func() error { return one.Decode(&fm) }) != nil {
			problems = append(problems, fmt.Sprintf("line %d: %s %s", line, k.Value, rule))
		}
	}
	return problems
}

// describeSyntaxError restates an error of the yaml parser. Only the line number
// is taken from it.
func describeSyntaxError(err error) error {
	if strings.HasPrefix(err.Error(), "yaml: unknown anchor") {
		return errors.New("front matter: a value starts with *, which YAML reads as a reference to an anchor that does not exist: put quotes around the value")
	}
	if line, ok := yamlsafe.SyntaxLine(err); ok {
		line++ // the block starts on line 2 of the file
		return fmt.Errorf("front matter: not valid YAML near line %d (the cause can be above or below it): look for a missing quote or bracket, wrong indentation, a tab, or a value that needs quotes because it contains a colon followed by a space", line)
	}
	return errors.New("front matter: not valid YAML: look in line 2 first for a missing quote or bracket, a tab, or a value that needs quotes because it contains a colon followed by a space; if line 2 is correct, save the file as UTF-8 without control characters")
}
