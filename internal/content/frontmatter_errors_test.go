package content

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"gopkg.in/yaml.v3"
)

// marker stands for a value that must reach no error and no log line.
const marker = "SECRETMARK"

const (
	wantText      = " must be a single text: if the value starts with [ or {, put quotes around it"
	wantDate      = " must be written like 2026-03-20 or 2026-03-20T14:30:00Z, without quotes"
	wantList      = " must be a list of text values, such as [docker, kubernetes]"
	wantDraft     = " must be true or false, without quotes"
	wantInt       = " must be a whole number, such as 5, without quotes"
	wantSlug      = "slug must be a plain name such as my-post, without slashes, backslashes or two dots in a row"
	wantTemplate  = "template must be a plain filename such as tutorial.html, without slashes, backslashes or two dots in a row"
	wantAnchor    = "a value starts with *, which YAML reads as a reference to an anchor that does not exist: put quotes around the value"
	wantHint      = " (the cause can be above or below it): look for a missing quote or bracket, wrong indentation, a tab, or a value that needs quotes because it contains a colon followed by a space"
	wantNoLine    = "not valid YAML: look in line 2 first for a missing quote or bracket, a tab, or a value that needs quotes because it contains a colon followed by a space; if line 2 is correct, save the file as UTF-8 without control characters"
	wantUnreadble = "cannot be read: write one field per line, such as title: My post"
)

func near(line string) string { return "not valid YAML near line " + line + wantHint }

func TestParseFrontMatter_Errors(t *testing.T) {
	// want is the whole error after "front matter: ". The block starts on line 2
	// of the file.
	tests := []struct{ name, block, want string }{
		{"date", "date: " + marker, "line 2: date" + wantDate},
		{"date out of range", "title: a\ndate: 2025-13-45", "line 3: date" + wantDate},
		{"updated", "updated: " + marker, "line 2: updated" + wantDate},
		{"alias into date", "x: &a " + marker + "\ndate: *a", "line 3: date" + wantDate},
		{"template", "template: ../" + marker, wantTemplate},
		{"template with a NUL", "template: \"" + marker + "\\0.html\"", wantTemplate},
		{"slug", "slug: ../" + marker, wantSlug},
		{"slug of a draft", "draft: true\nslug: ../" + marker, wantSlug},
		{"tags", "tags: not-a-list-of-" + marker, "line 2: tags" + wantList},
		{"short value", "tags: MARK", "line 2: tags" + wantList},
		{"short draft", "draft: MARK", "line 2: draft" + wantDraft},
		{"custom tag", "title: a\nweight: !!" + marker + " x", "line 3: weight" + wantInt},
		{"core tag on a wrong value", "reading_time: !!int " + marker, "line 2: reading_time" + wantInt},
		{"text field", "title: [" + marker + "]", "line 2: title" + wantText},
		{"unknown anchor", "title: *" + marker, wantAnchor},
		{"known key twice", "title: a\nslug: b\ntitle: " + marker, "line 4: title is already set in line 2: keep one of them"},
		{"pasted key twice", marker + ": 1\nx: 2\n" + marker + ": 3", "line 4: this key is already used in line 2: keep one of them"},
		{"alias key twice, anchor named like a field", "x: &title " + marker + "\n? *title\n: 1\n? *title\n: 2", "line 5: this key is already used in line 3: keep one of them"},
		{"root not a mapping", marker, wantUnreadble},
		{"merge", "<<: " + marker, wantUnreadble},
		// yaml.v3 panics on a key that is itself a list or a mapping, next to
		// "<<": in the whole block's decode, and again in the date's alone.
		{"panic in a field decode", "updated: \"x\"\ndate: {? {a: 1} : 2, <<: {b: 1}}", "line 2: updated" + wantDate + "; line 3: date" + wantDate},
		{"panic in the first decode", "date: {? {a: 1} : 2, <<: {b: 1}}", "line 2: date" + wantDate},
		{"panic with no field to name", "? {a: 1}\n: 2\n<<: {title: " + marker + "}", wantUnreadble},
		{"two fields", "title: a\ntags: " + marker + "\nweight: " + marker, "line 3: tags" + wantList + "; line 4: weight" + wantInt},
		{
			"more than five", "date: x\nupdated: x\ndraft: x\ntags: x\nweight: x\nreading_time: x\ncategories: " + marker,
			"line 2: date" + wantDate + "; line 3: updated" + wantDate + "; line 4: draft" + wantDraft +
				"; line 5: tags" + wantList + "; line 6: weight" + wantInt + "; and 2 more",
		},
		// File lines of syntax errors: the scanner, then the parser.
		{"scanner error", "title: a\nslug: b: " + marker, near("3")},
		{"parser: ] missing", "title: a\ntags: [" + marker, near("3")},
		{"parser: } missing", "title: a\nx: {" + marker, near("3")},
		{"parser: node", "title: a\nx: [ , " + marker + "]", near("3")},
		{"parser: key", "title: a\nslug: \"b\" " + marker, near("3")},
		{"parser: tag handle", "title: a\nslug: !a!b " + marker, near("3")},
		{"parser: document start", "%TAG !a! x\n" + marker, near("3")},
		{"parser: %YAML twice", "%YAML 1.1\n%YAML 1.1\n" + marker, near("3")},
		{"parser: %YAML version", "# c\n%YAML 1.2\n" + marker, near("3")},
		{"parser: %TAG twice", "%TAG !a! x\n%TAG !a! y\n" + marker, near("3")},
		{"reported above the cause", "title: a\ntags:\n  - a\n  b: " + marker, near("4")},
		{"reported below the cause", "title: \"" + marker + "\nb: 2\nc: 3\nd: 4", near("5")},
		{"no line: first line", "title: Foo: " + marker, wantNoLine},
		{"no line: encoding", "title: a\nslug: \x01" + marker, wantNoLine},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fm, body, err := ParseFrontMatter([]byte("---\n" + tc.block + "\n---\nbody\n"))
			if fm != nil || body != nil || err == nil {
				t.Fatalf("ParseFrontMatter() = %v, %q, %v; want only an error", fm, body, err)
			}
			if got := err.Error(); got != "front matter: "+tc.want {
				t.Errorf("error = %s\nwant    front matter: %s", got, tc.want)
			}
			if strings.Contains(err.Error(), "MARK") {
				t.Errorf("error holds a value of the file: %v", err)
			}
			var typeErr *yaml.TypeError
			var timeErr *time.ParseError
			if errors.As(err, &typeErr) || errors.As(err, &timeErr) {
				t.Error("the error of yaml or time can be reached through the returned one")
			}
		})
	}
}

func TestGuardYAML_DropsWhatItRecovers(t *testing.T) {
	err := guardYAML(func() error { panic(marker) })
	if !errors.Is(err, errYAMLPanic) || strings.Contains(err.Error(), marker) {
		t.Fatalf("guardYAML() = %v, want errYAMLPanic", err)
	}
	if got := describeSyntaxError(err).Error(); got != "front matter: "+wantNoLine {
		t.Errorf("describeSyntaxError() = %s", got)
	}
}

func TestDescribeSyntaxError_UnknownTextIsNotPrinted(t *testing.T) {
	for in, want := range map[string]string{
		"yaml: " + marker:                        wantNoLine,
		"yaml: line 3: " + marker:                near("4"),
		"parsing " + marker + ": yaml: line 3: ": wantNoLine,
	} {
		if got := describeSyntaxError(errors.New(in)).Error(); got != "front matter: "+want {
			t.Errorf("describeSyntaxError(%q) = %s", in, got)
		}
	}
}

func TestFieldRules_CoverEveryFrontMatterField(t *testing.T) {
	typ := reflect.TypeOf(FrontMatter{})
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("yaml"), ",")
		if fieldRules[name] == "" {
			t.Errorf("field %q has no rule text", name)
		}
	}
	if len(fieldRules) != typ.NumField() {
		t.Errorf("fieldRules has %d entries for %d fields", len(fieldRules), typ.NumField())
	}
}

func TestScan_ParseErrorKeepsValuesOutOfTheLog(t *testing.T) {
	contentFS := fstest.MapFS{"posts/a.md": &fstest.MapFile{Data: []byte("---\ndraft: true\nslug: ../" + marker + "\n---\nbody\n")}}
	var buf bytes.Buffer
	if _, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(contentFS); err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if want := `reason=parse path=posts/a.md error="front matter: ` + wantSlug + `"`; !strings.Contains(buf.String(), want) {
		t.Errorf("log does not carry %s:\n%s", want, buf.String())
	}
	if strings.Contains(buf.String(), marker) {
		t.Errorf("log holds a value of the file:\n%s", buf.String())
	}
}
