package yamlsafe

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf16"

	"gopkg.in/yaml.v3"
)

// same is n copies of one key, different is n keys, all on their own lines.
func same(n int, key string) string { return strings.Repeat(key+": 1\n", n) }

func different(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s%d: 1\n", prefix, i)
	}
	return b.String()
}

func flow(block string) string {
	return "{" + strings.ReplaceAll(strings.TrimSuffix(block, "\n"), "\n", ", ") + "}"
}

func TestCheck(t *testing.T) {
	long := strings.Repeat("k", 1000)
	for _, tc := range []struct {
		name, doc string
		want      error
		alias     int // line of the refused alias
	}{
		{name: "1414 different keys", doc: different("k", 1414)},
		{name: "1415 different keys", doc: different("k", 1415), want: ErrTooCostly},
		{name: "174 copies", doc: same(174, "a")},
		{name: "175 copies", doc: same(175, "a"), want: ErrTooCostly},
		{name: "43 copies of a long key", doc: same(43, long)},
		{name: "44 copies of a long key", doc: same(44, long), want: ErrTooCostly},
		{name: "nested", doc: "a: {b: [" + flow(same(175, "c")) + "]}", want: ErrTooCostly},
		{name: "a mapping as a key", doc: "? " + flow(same(175, "c")) + "\n: 1", want: ErrTooCostly},
		{name: "two mappings within", doc: "a: " + flow(different("k", 1000)) + "\nb: " + flow(different("k", 1000))},
		{name: "two mappings count together", doc: "a: " + flow(different("k", 1001)) + "\nb: " + flow(different("k", 1001)), want: ErrTooCostly},
		{name: "anchor alone", doc: "a: &x 1\nb: [&y 2]"},
		{name: "alias as a value", doc: "a: &x 1\nb: *x", alias: 2},
		{name: "alias in a list", doc: "a: &x 1\nb:\n  - *x", alias: 3},
		{name: "alias as a key", doc: "a: &x k\n? *x\n: 1", alias: 2},
		{name: "alias merged", doc: "a: &x {b: 1}\n<<: *x", alias: 2},
		{name: "alias in its own anchor", doc: "a: &x [*x]", alias: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := Parse([]byte(tc.doc))
			var alias *AliasError
			switch {
			case tc.alias != 0:
				if !errors.As(err, &alias) || alias.Line != tc.alias || doc != nil {
					t.Errorf("Parse() = %v, %v; want only an alias in line %d", doc, err, tc.alias)
				}
			case !errors.Is(err, tc.want):
				t.Errorf("Parse() error = %v, want %v", err, tc.want)
			case doc == nil:
				t.Error("Parse() returned no node")
			}
		})
	}
}

// utf16Text encodes s with a byte order mark.
func utf16Text(order binary.AppendByteOrder, s string) string {
	b := order.AppendUint16(nil, 0xFEFF)
	for _, u := range utf16.Encode([]rune(s)) {
		b = order.AppendUint16(b, u)
	}
	return string(b)
}

func TestParse_TagDirective(t *testing.T) {
	const directive = "%TAG !e! tag:prefix,2000:\n--- \n!e!x a: 1\n"
	for name, doc := range map[string]string{
		"plain":                directive,
		"tab after TAG":        strings.Replace(directive, "%TAG ", "%TAG\t", 1),
		"after a comment":      "# c\n" + directive,
		"after %YAML":          "%YAML 1.1\n" + directive,
		"comment ends in CR":   "# c\r" + directive,
		"comment ends in NEL":  "# c\u0085" + directive,
		"comment ends in LS":   "# c\u2028" + directive,
		"comment ends in PS":   "# c\u2029" + directive,
		"after a UTF-8 BOM":    "\ufeff" + directive,
		"UTF-16 little endian": utf16Text(binary.LittleEndian, directive),
		"UTF-16 big endian":    utf16Text(binary.BigEndian, directive),
	} {
		t.Run(name, func(t *testing.T) {
			// The control: without the check, yaml.v3 would apply the directive.
			var node yaml.Node
			if err := yaml.Unmarshal([]byte(doc), &node); err != nil {
				t.Fatalf("yaml.v3 refuses the document itself: %v", err)
			}
			if tag := node.Content[0].Content[0].Tag; tag != "tag:prefix,2000:x" {
				t.Fatalf("yaml.v3 did not apply the directive: tag %q", tag)
			}
			if _, err := Parse([]byte(doc)); !errors.Is(err, ErrTagDirective) {
				t.Errorf("Parse() error = %v, want ErrTagDirective", err)
			}
		})
	}
	for name, doc := range map[string]string{
		"%YAML":                  "%YAML 1.1\n--- \na: 1\n",
		"text about %TAG":        "description: about %TAG\n--- \n",
		"%TAG ! and no document": "description: about %TAG ! here\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc)); err != nil {
				t.Errorf("Parse() error = %v", err)
			}
		})
	}
}

func TestGuard_DropsWhatItRecovers(t *testing.T) {
	const marker = "SECRETMARK"
	err := Guard(func() error { panic(marker) })
	if !errors.Is(err, ErrPanic) || strings.Contains(err.Error(), marker) {
		t.Fatalf("Guard() = %v, want ErrPanic", err)
	}
}
