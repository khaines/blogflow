package content

import (
	"strings"
	"testing"
)

const (
	wantTooMany = "too many keys, or one key too many times: keep only the fields that you need"
	wantTag     = "a %TAG directive is not allowed: remove it"
)

// repeats is n times the same line, the first key in line 2 of the file.
func repeats(n int, line string) string { return strings.Repeat(line+"\n", n) }

func TestParseFrontMatter_RefusedBeforeTheDecode(t *testing.T) {
	// 175 copies of a short key are one more than the budget allows.
	flow := "{" + strings.TrimSuffix(strings.Repeat("a: 1, ", 175), ", ") + "}"
	rootTitles := "front matter: line 3: title is already set in line 2: keep one of them; line 4: title is already set in line 2: keep one of them; " +
		"line 5: title is already set in line 2: keep one of them; line 6: title is already set in line 2: keep one of them; " +
		"line 7: title is already set in line 2: keep one of them; and 169 more"
	for _, tc := range []struct{ name, block, want string }{
		// The text of a repeated key stays, and no value is decoded: "date: x" is not named.
		{"repeats at the root", "date: x\n" + repeats(175, "weight: 1"), "front matter: line 4: weight is already set in line 3: keep one of them; line 5: weight is already set in line 3: keep one of them; " +
			"line 6: weight is already set in line 3: keep one of them; line 7: weight is already set in line 3: keep one of them; " +
			"line 8: weight is already set in line 3: keep one of them; and 169 more"},
		{"repeated titles", repeats(175, "title: a"), rootTitles},
		{"nested under a field", "title: " + flow, "front matter: " + wantTooMany},
		{"nested under an unknown key", "x: " + flow, "front matter: " + wantTooMany},
		{"alias", "x: &a SECRETMARK\ntags: [*a]", "front matter: line 3" + wantAlias},
		{"%TAG", "%TAG !e! tag:SECRETMARK,2000:\n--- # the block goes on\ntitle: a", "front matter: " + wantTag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fm, body, err := ParseFrontMatter([]byte("---\n" + tc.block + "\n---\nbody\n"))
			if fm != nil || body != nil || err == nil || err.Error() != tc.want {
				t.Errorf("ParseFrontMatter() = %v, %q, %v; want the error %s", fm, body, err, tc.want)
			}
		})
	}
}

func TestParseFrontMatter_AcceptedWithinTheBudget(t *testing.T) {
	for name, block := range map[string]string{
		"repeats under an unknown key": "title: a\nx:\n" + repeats(100, "  b: 1"),
		"inline merge":                 "<<: {title: a}",
		"anchor without an alias":      "title: &t a",
		"empty":                        "",
		"only a comment":               "# nothing",
	} {
		t.Run(name, func(t *testing.T) {
			fm, _, err := ParseFrontMatter([]byte("---\n" + block + "\n---\nbody\n"))
			if err != nil || fm == nil {
				t.Fatalf("ParseFrontMatter() = %v, %v", fm, err)
			}
			if strings.Contains(block, "title") && fm.Title != "a" {
				t.Errorf("title = %q, want a", fm.Title)
			}
		})
	}
}

// Keys repeated at the root give the same text with and without the budget. Only
// the work tells them apart: yaml.v3 builds one error for each of 499,500 pairs.
func TestParseFrontMatter_RepeatedKeysAreNotDecoded(t *testing.T) {
	data := []byte("---\n" + repeats(1000, "a: 1") + "---\n")
	allocs := testing.AllocsPerRun(1, func() {
		if _, _, err := ParseFrontMatter(data); err == nil {
			t.Fatal("ParseFrontMatter() accepted 1,000 copies of one key")
		}
	})
	if allocs > 100_000 {
		t.Errorf("ParseFrontMatter() made %.0f allocations, want at most 100,000", allocs)
	}
}
