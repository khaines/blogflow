package content

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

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

var errYAMLPanic = errors.New("yaml.v3 panicked")

// guardYAML runs one yaml.v3 call and turns a panic into an error: yaml.v3 panics
// on some input, such as a key that is itself a list or a mapping, next to "<<",
// and one file must not end the process. The recovered value can hold file text, so it is dropped.
func guardYAML(decode func() error) (err error) {
	defer func() {
		if recover() != nil {
			err = errYAMLPanic
		}
	}()
	return decode()
}

// maxFieldProblems bounds the log line: a 64 KiB block can hold thousands.
const maxFieldProblems = 5

// describeYAMLError explains why the front matter block could not be decoded. It
// only explains: yaml.Unmarshal into FrontMatter has already refused the block.
func describeYAMLError(fmData []byte) error {
	var doc yaml.Node
	if err := guardYAML(func() error { return yaml.Unmarshal(fmData, &doc) }); err != nil {
		return describeSyntaxError(err)
	}

	var problems []string
	if len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		problems = fieldProblems(doc.Content[0].Content)
	}
	if len(problems) == 0 {
		return errors.New("front matter: cannot be read: write one field per line, such as title: My post")
	}
	if more := len(problems) - maxFieldProblems; more > 0 {
		problems = append(problems[:maxFieldProblems], fmt.Sprintf("and %d more", more))
	}
	return errors.New("front matter: " + strings.Join(problems, "; "))
}

// fieldProblems reports, in the order of the file, the keys used twice and the
// fields whose value cannot be decoded. pairs is the content of a mapping node.
func fieldProblems(pairs []*yaml.Node) []string {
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
		// The value of an alias key is the anchor's name, which is file text.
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
		if !known {
			continue
		}
		// Each field is decoded once, alone, into the type the struct gives it.
		var fm FrontMatter
		one := yaml.Node{Kind: yaml.MappingNode, Content: pairs[i : i+2]}
		if guardYAML(func() error { return one.Decode(&fm) }) != nil {
			problems = append(problems, fmt.Sprintf("line %d: %s %s", line, k.Value, rule))
		}
	}
	return problems
}

var yamlLine = regexp.MustCompile(`^yaml: line (\d+): `)

// describeSyntaxError restates an error of the yaml parser. Only the line number
// is taken from it.
func describeSyntaxError(err error) error {
	msg := err.Error()
	if strings.HasPrefix(msg, "yaml: unknown anchor") {
		return errors.New("front matter: a value starts with *, which YAML reads as a reference to an anchor that does not exist: put quotes around the value")
	}
	if m := yamlLine.FindStringSubmatch(msg); m != nil {
		if line, convErr := strconv.Atoi(m[1]); convErr == nil {
			line++ // the block starts on line 2 of the file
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
			return fmt.Errorf("front matter: not valid YAML near line %d (the cause can be above or below it): look for a missing quote or bracket, wrong indentation, a tab, or a value that needs quotes because it contains a colon followed by a space", line)
		}
	}
	return errors.New("front matter: not valid YAML: look in line 2 first for a missing quote or bracket, a tab, or a value that needs quotes because it contains a colon followed by a space; if line 2 is correct, save the file as UTF-8 without control characters")
}
