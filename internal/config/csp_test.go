package config

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

func TestDefaultCSPConfig(t *testing.T) {
	t.Parallel()
	cfg := Default()
	if want := []string{"'self'", "https:", "data:"}; !reflect.DeepEqual(cfg.Server.CSP.ImgSrc, want) {
		t.Errorf("server.csp.img_src default = %#v, want %#v", cfg.Server.CSP.ImgSrc, want)
	}
	if want := []string{"'self'", "https:"}; !reflect.DeepEqual(cfg.Server.CSP.FontSrc, want) {
		t.Errorf("server.csp.font_src default = %#v, want %#v", cfg.Server.CSP.FontSrc, want)
	}
	if want := []string{"'self'"}; !reflect.DeepEqual(cfg.Server.CSP.StyleSrc, want) {
		t.Errorf("server.csp.style_src default = %#v, want %#v", cfg.Server.CSP.StyleSrc, want)
	}
	if err := Validate(cfg); err != nil {
		t.Errorf("default config must validate, got: %v", err)
	}
}

func TestLoad_CSPFromYAML(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte(`
server:
  csp:
    img_src: ["'self'", "data:", "https://images.example.com"]
    font_src: ["'self'"]
    style_src: ["'self'", "'sha256-K7gNU3sdo+OL0wNhqoVWhr3g6s1xYv72ol/pe4BsQO0='"]
`)},
	}

	cfg, err := NewLoader(fsys).Load()
	if err != nil {
		t.Fatalf("loading config: %v", err)
	}

	if want := []string{"'self'", "data:", "https://images.example.com"}; !reflect.DeepEqual(cfg.Server.CSP.ImgSrc, want) {
		t.Errorf("img_src = %#v, want %#v", cfg.Server.CSP.ImgSrc, want)
	}
	if want := []string{"'self'"}; !reflect.DeepEqual(cfg.Server.CSP.FontSrc, want) {
		t.Errorf("font_src = %#v, want %#v", cfg.Server.CSP.FontSrc, want)
	}
	if want := []string{"'self'", testSHA256}; !reflect.DeepEqual(cfg.Server.CSP.StyleSrc, want) {
		t.Errorf("style_src = %#v, want %#v", cfg.Server.CSP.StyleSrc, want)
	}
}

func TestLoad_CSPEnvOverrides(t *testing.T) {
	t.Setenv("BLOGFLOW_SERVER_CSP_IMG_SRC", "'self', data:, https://images.example.com")
	t.Setenv("BLOGFLOW_SERVER_CSP_FONT_SRC", "'self'")
	t.Setenv("BLOGFLOW_SERVER_CSP_STYLE_SRC", "'self', "+testSHA512)

	cfg, err := NewLoader(fstest.MapFS{}).Load()
	if err != nil {
		t.Fatalf("loading config: %v", err)
	}

	if want := []string{"'self'", "data:", "https://images.example.com"}; !reflect.DeepEqual(cfg.Server.CSP.ImgSrc, want) {
		t.Errorf("img_src = %#v, want %#v", cfg.Server.CSP.ImgSrc, want)
	}
	if want := []string{"'self'"}; !reflect.DeepEqual(cfg.Server.CSP.FontSrc, want) {
		t.Errorf("font_src = %#v, want %#v", cfg.Server.CSP.FontSrc, want)
	}
	if want := []string{"'self'", testSHA512}; !reflect.DeepEqual(cfg.Server.CSP.StyleSrc, want) {
		t.Errorf("style_src = %#v, want %#v", cfg.Server.CSP.StyleSrc, want)
	}
}

// An environment variable that is set but lists nothing is a startup error, not a
// silent fallback to the default: the operator meant something and must be told
// the value did not arrive.
func TestLoad_CSPEnvOverrideEmptyIsAnError(t *testing.T) {
	for _, value := range []string{"", "   ", " , ", ","} {
		t.Setenv("BLOGFLOW_SERVER_CSP_IMG_SRC", value)
		_, err := NewLoader(fstest.MapFS{}).Load()
		if err == nil {
			t.Fatalf("value %q: expected an error for an env var that resolves to no sources", value)
		}
		want := "env var BLOGFLOW_SERVER_CSP_IMG_SRC is set but lists no sources. Remove it to use the default, or give it a value"
		if !strings.Contains(err.Error(), want) {
			t.Errorf("value %q: error should contain %q, got: %v", value, want, err)
		}
	}
}

// cspMessageCases is one row per validator check, each asserting the exact
// message an operator sees. The messages are a contract: they say which position
// failed and what to write instead, and none of them echoes the refused value.
func cspMessageCases() []struct {
	name  string
	list  CSPList
	value any // []string, or a single string for the one-entry rows
	want  string
} {
	long := "https://" + strings.Repeat("a", 250) // 258 bytes
	var many []string
	for i := 0; i < maxCSPSources+1; i++ {
		many = append(many, "https://h"+string(rune('a'+i%26))+".example.com")
	}
	return []struct {
		name  string
		list  CSPList
		value any
		want  string
	}{
		{
			name: "check 1: empty list, images",
			list: CSPImgSrc, value: []string{},
			want: "must list at least one source. Remove the key to use the default, or list only 'none', with the single quotes, to allow nothing",
		},
		{
			name: "check 1: empty list, styles",
			list: CSPStyleSrc, value: []string{},
			want: "must list at least one source. Remove the key to use the default",
		},
		{
			name: "check 2: too many sources",
			list: CSPImgSrc, value: many,
			want: "has 33 sources; the limit is 32",
		},
		{
			name: "check 3: source too long",
			list: CSPImgSrc, value: []string{long},
			want: "source 1 is longer than 256 bytes",
		},
		{
			name: "check 4: a space",
			list: CSPImgSrc, value: []string{"https://images.example.com data:"},
			want: "source 1 must be a single source, without spaces, commas or semicolons. In site.yaml, write each source as its own list item. In the environment variable, put a comma between sources",
		},
		{
			name: "check 4: a semicolon",
			list: CSPImgSrc, value: []string{"'self'", "https:;script-src"},
			want: "source 2 must be a single source, without spaces, commas or semicolons. In site.yaml, write each source as its own list item. In the environment variable, put a comma between sources",
		},
		{
			name: "check 4: a comma",
			list: CSPStyleSrc, value: []string{"'self',https:"},
			want: "source 1 must be a single source, without spaces, commas or semicolons. In site.yaml, write each source as its own list item. In the environment variable, put a comma between sources",
		},
		{
			name: "check 4: a double quote",
			list: CSPImgSrc, value: []string{`https://images.example.com"`},
			want: "source 1 contains a character that is not allowed, such as a double quote, a question mark or a letter outside ASCII. Use a form such as https://images.example.com",
		},
		{
			name: "check 4: a non-ASCII letter",
			list: CSPImgSrc, value: []string{"https://bücher.example"},
			want: "source 1 contains a character that is not allowed, such as a double quote, a question mark or a letter outside ASCII. Use a form such as https://images.example.com",
		},
		{
			name: "check 4: an empty entry",
			list: CSPImgSrc, value: []string{""},
			want: "source 1 is empty. Remove it, or give it a value",
		},
		{
			name: "check 5: a padded nonce in style_src",
			list: CSPStyleSrc, value: []string{"'nonce-MTIzNDU2Nzg5MA=='"},
			want: nonceMessage,
		},
		{
			name: "check 6: a hash without its quotes",
			list: CSPStyleSrc, value: []string{"sha256-K7gNU3sdo+OL0wNhqoVWhr3g6s1xYv72ol/pe4BsQO0="},
			want: hashQuotesMessage,
		},
		{
			name: "check 6: a hash that is too short",
			list: CSPStyleSrc, value: []string{"'sha256-K7gNU3sdo+OL0wNhqoVWhr3g6s1xYv72ol/pe4BsQ'"},
			want: notAHashMessage,
		},
		{
			name: "check 7: a keyword in the wrong case",
			list: CSPImgSrc, value: []string{"'SELF'"},
			want: "source 1 is not a keyword that this list accepts. Use 'self', a scheme such as https:, or a host such as https://images.example.com",
		},
		{
			name: "check 7: 'none' in style_src",
			list: CSPStyleSrc, value: []string{"'none'"},
			want: "'none' would block the site's own stylesheet. Use 'self'",
		},
		{
			name: "check 8: a bare keyword, accepted by the list",
			list: CSPImgSrc, value: []string{"self"},
			want: "source 1 must be written 'self', with the single quotes. YAML and shells remove them unless double quotes go around the value",
		},
		{
			name: "check 8: a bare keyword this list refuses",
			list: CSPImgSrc, value: []string{"unsafe-eval"},
			want: "source 1 is not a keyword that this list accepts. Use 'self', a scheme such as https:, or a host such as https://images.example.com",
		},
		{
			name: "check 8: a keyword that style_src refuses",
			list: CSPStyleSrc, value: []string{"unsafe-eval"},
			want: "source 1 is not a keyword that this list accepts. Use 'self', 'unsafe-inline', or a host such as https://styles.example.com",
		},
		{
			name: "check 9: a bare scheme",
			list: CSPImgSrc, value: []string{"'self'", "https"},
			want: "source 2 must be written https:, with a colon",
		},
		{
			name: "check 10: a single word",
			list: CSPImgSrc, value: []string{"example"},
			want: "source 1 is not a valid source. Use a scheme such as https:, or a host such as https://images.example.com",
		},
		{
			name: "check 11: 'none' next to another source",
			list: CSPImgSrc, value: []string{"'none'", "'self'"},
			want: "'none' must be the only source, because browsers ignore it next to others. Remove 'none', or remove the other sources",
		},
	}
}

func TestValidateCSPList_MessagePerCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range cspMessageCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var values []string
			switch v := tc.value.(type) {
			case []string:
				values = v
			case string:
				values = []string{v}
			}

			errs := ValidateCSPList(tc.list, values)
			if len(errs) == 0 {
				t.Fatalf("expected %q, got no error", tc.want)
			}
			if errs[0].Message != tc.want {
				t.Errorf("message = %q, want %q", errs[0].Message, tc.want)
			}
			// A refused value can hold anything — a secret, a header break, a
			// split directive — so a message must never echo one back. This is
			// the claim that matters, and it is checked on the values that could
			// carry something: the ones with a separator, a quote, an '=' or a
			// non-ASCII byte.
			for _, e := range errs {
				// Every refused value is checked, not only the ones that carry a
				// separator: a message that repeats an ordinary host is just as
				// wrong. The fixed keyword and scheme vocabulary is the only
				// exception, because a message quotes those on purpose.
				for _, v := range values {
					if isVocabulary(v) || v == "" {
						continue
					}
					if messageEchoes(e.Message, v) {
						t.Errorf("message %q repeats the refused value", e.Message)
					}
				}
				if _, ok := e.Value.(string); ok {
					t.Errorf("FieldError.Value is a string; it must hold a position, not a value")
				}
			}
		})
	}
}

func TestValidateCSPList_AcceptsTheBoundaries(t *testing.T) {
	t.Parallel()

	// 32 short, distinct hosts: the count limit is inclusive.
	var thirtyTwo []string
	for i := 0; i < maxCSPSources; i++ {
		thirtyTwo = append(thirtyTwo, "https://h"+string(rune('a'+i%26))+string(rune('a'+i/26))+".example.com")
	}
	if errs := ValidateCSPList(CSPImgSrc, thirtyTwo); len(errs) != 0 {
		t.Fatalf("32 sources must be accepted, got: %v", errs)
	}

	// One entry of exactly 256 bytes is accepted; 257 is not (check 3 covers the
	// refusal).
	atLimit := "https://" + strings.Repeat("a", 256-len("https://"))
	if errs := ValidateCSPList(CSPImgSrc, []string{atLimit}); len(errs) != 0 {
		t.Fatalf("a 256-byte source must be accepted, got: %v", errs)
	}

	for _, value := range []string{
		"'self'", "'none'", "data:", "blob:", "https:", "*", "*.example.com",
		"https://images.example.com", "http://localhost:8080",
		"https://cdn.example.com/assets/", "https://*.example.com",
		"https://images.example.com:8443/img", "https://*",
	} {
		if errs := ValidateCSPList(CSPImgSrc, []string{value}); len(errs) != 0 {
			t.Errorf("value %q must be accepted, got: %v", value, errs)
		}
	}
	for _, value := range []string{"'self'", "'unsafe-inline'", "https:", "https://styles.example.com"} {
		if errs := ValidateCSPList(CSPStyleSrc, []string{value}); len(errs) != 0 {
			t.Errorf("style value %q must be accepted, got: %v", value, errs)
		}
	}
}

// The three lists share one header, so their sizes are checked together. A
// validator-accepted configuration produced a 24 KB header before this check
// (#371 F12), which is a 502 behind nginx rather than a page.
func TestValidateCSPList_TotalSize(t *testing.T) {
	t.Parallel()

	// Three lists whose joined lengths add up to just under the limit are
	// accepted.
	entry := func(tag string, n int) string {
		return "https://" + tag + strings.Repeat("a", n-len("https://")-len(tag))
	}
	img := func(n int) []string {
		return []string{entry("one", n), entry("two", n), entry("three", n)}
	}
	font := func(n int) []string {
		return []string{entry("four", n), entry("five", n), entry("six", n)}
	}

	atLimit := CSPConfig{ImgSrc: img(255), FontSrc: font(253), StyleSrc: []string{"'self'"}}
	total := CSPSerializedBytes(atLimit)
	if total > maxCSPSerializedBytes {
		t.Fatalf("fixture is %d bytes, above the limit; the test needs one at or below it", total)
	}
	if errs := ValidateCSPSources(atLimit); len(errs) != 0 {
		t.Fatalf("%d bytes together must be accepted, got: %v", total, errs)
	}

	// A longer font list pushes the three over the limit.
	over := CSPConfig{ImgSrc: img(255), FontSrc: font(255), StyleSrc: []string{"'self'"}}
	if got := CSPSerializedBytes(over); got <= maxCSPSerializedBytes {
		t.Fatalf("fixture is %d bytes, which is still under the limit", got)
	}
	errs := ValidateCSPSources(over)
	if len(errs) != 1 {
		t.Fatalf("expected exactly the total-size error, got: %v", errs)
	}
	if errs[0].Field != "server.csp" {
		t.Errorf("field = %q, want server.csp", errs[0].Field)
	}
	wantPrefix := "the source lists are "
	if !strings.HasPrefix(errs[0].Message, wantPrefix) {
		t.Errorf("message = %q, want it to start with %q", errs[0].Message, wantPrefix)
	}
	if !strings.Contains(errs[0].Message, "; the limit is 1536, because reverse proxies limit the size of response headers. Use fewer or shorter sources, for example https://*.example.com for several hosts") {
		t.Errorf("message = %q, want the size limit and the advice", errs[0].Message)
	}
}

// Validate must refuse a broken list through Load, naming the field, so the
// process stops instead of serving a wider policy than the operator wrote.
func TestValidate_CSPRejectsUnsafeSources(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		field  string
	}{
		{
			name:   "img source with a directive separator",
			mutate: func(c *Config) { c.Server.CSP.ImgSrc = []string{"'self'", "https:; script-src 'unsafe-inline'"} },
			field:  "server.csp.img_src",
		},
		{
			name:   "font source with whitespace",
			mutate: func(c *Config) { c.Server.CSP.FontSrc = []string{"https://fonts.example.com data:"} },
			field:  "server.csp.font_src",
		},
		{
			name:   "style source with a comma",
			mutate: func(c *Config) { c.Server.CSP.StyleSrc = []string{"'self',https:"} },
			field:  "server.csp.style_src",
		},
		{
			name:   "empty img list",
			mutate: func(c *Config) { c.Server.CSP.ImgSrc = []string{} },
			field:  "server.csp.img_src",
		},
		{
			name:   "empty font list",
			mutate: func(c *Config) { c.Server.CSP.FontSrc = []string{} },
			field:  "server.csp.font_src",
		},
		{
			name: "oversized source",
			mutate: func(c *Config) {
				c.Server.CSP.StyleSrc = []string{"https://" + strings.Repeat("a", 250) + ".example.com"}
			},
			field: "server.csp.style_src",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Default()
			tc.mutate(cfg)

			err := Validate(cfg)
			if err == nil {
				t.Fatalf("expected a validation error, got nil")
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Errorf("error should name %s, got: %v", tc.field, err)
			}
		})
	}
}

// A Config built without Load can hold a refused list. The policy must degrade to
// 'self' — the restrictive direction — rather than to the permissive default.
func TestEffectiveCSPSources(t *testing.T) {
	t.Parallel()

	if got := EffectiveCSPSources(CSPImgSrc, nil); !reflect.DeepEqual(got, []string{"'self'", "https:", "data:"}) {
		t.Errorf("an absent list must use the default, got %#v", got)
	}
	if got := EffectiveCSPSources(CSPImgSrc, []string{"'self'", "data:"}); !reflect.DeepEqual(got, []string{"'self'", "data:"}) {
		t.Errorf("a valid list must be used as written, got %#v", got)
	}
	if got := EffectiveCSPSources(CSPImgSrc, []string{"'self'", "https:;script-src"}); !reflect.DeepEqual(got, []string{"'self'"}) {
		t.Errorf("a refused list must fall back to 'self', got %#v", got)
	}
	if got := EffectiveCSPSources(CSPStyleSrc, []string{"'none'"}); !reflect.DeepEqual(got, []string{"'self'"}) {
		t.Errorf("style_src 'none' is refused, so the fallback is 'self', got %#v", got)
	}
	// An empty non-nil list is a list the operator wrote, and the validator
	// refuses it, so it takes the restrictive fallback, not the permissive
	// default. Only an absent key means "use the default".
	for _, list := range []CSPList{CSPImgSrc, CSPFontSrc, CSPStyleSrc} {
		if got := EffectiveCSPSources(list, []string{}); !reflect.DeepEqual(got, []string{"'self'"}) {
			t.Errorf("%s: an empty non-nil list must give 'self', got %#v", list.field(), got)
		}
		if got := EffectiveCSPSources(list, nil); !reflect.DeepEqual(got, list.defaults()) {
			t.Errorf("%s: a nil list must give the default, got %#v", list.field(), got)
		}
	}
}

// isVocabulary reports whether v is one of the fixed keywords or schemes a
// message quotes on purpose. Everything else is a value that must not be echoed.
func isVocabulary(v string) bool {
	switch strings.ToLower(v) {
	case "self", "none", "unsafe-inline", "unsafe-eval", "unsafe-hashes",
		"'self'", "'none'", "'unsafe-inline'", "'unsafe-eval'", "'unsafe-hashes'",
		"http", "https", "data", "blob",
		"http:", "https:", "data:", "blob:":
		return true
	}
	return false
}

// The messages of check 5 and 6 and of the list with a hash, pinned here once.
const (
	nonceMessage      = "source 1 is a nonce, which BlogFlow does not support. Move the styles to a file under static/, or use the hash of the <style> block, or add 'unsafe-inline'"
	hashQuotesMessage = "source 1 must be written with the single quotes around the hash. YAML and shells remove them unless double quotes go around the value"
	notAHashMessage   = "source 1 is not a hash that BlogFlow accepts. Write 'sha256-, 'sha384- or 'sha512- (the name in lower case), the digest in base64 with + and /, and a closing quote, as Chrome's console prints it for a blocked style block"
	hashAndInline     = "has 'unsafe-inline' and a hash, and browsers ignore 'unsafe-inline' next to a hash. Keep one of the two"
)

// One hash of each kind, as a browser's console prints it.
const (
	testSHA256 = "'sha256-K7gNU3sdo+OL0wNhqoVWhr3g6s1xYv72ol/pe4BsQO0='"
	testSHA384 = "'sha384-oqVuAfXRKap7fdgcCY5uykM6+R9GqQ8K/uxy9rx7HNQlGYl1kPzQho1wx4JwY8wC'"
	testSHA512 = "'sha512-z4PhNX7vuL3xVChQ1m2AB9Yg5AULVxXcg/SpIdNs6c5H0NE8XYXysP+DGNKHfuwvY7kxvUdBeoGlODJ6+SfaPg=='"
)

// A nonce is matched by its prefix, quoted or not, padded or not, in any case.
func TestValidateCSPList_NonceQuotedOrNot(t *testing.T) {
	t.Parallel()

	for _, value := range []string{
		"'nonce-MTIzNDU2Nzg5MA=='",
		"nonce-MTIzNDU2Nzg5MA==",
		"'Nonce-MTIzNDU2Nzg5MA=='",
	} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			errs := ValidateCSPList(CSPStyleSrc, []string{value})
			if len(errs) != 1 || errs[0].Message != nonceMessage {
				t.Errorf("value %q: errors = %v, want %q", value, errs, nonceMessage)
			}
		})
	}

	// A host that merely begins with the letters is a host, not a hash.
	for _, value := range []string{"https://sha256-cdn.example.com", "https://nonce-images.example.com"} {
		for _, list := range []CSPList{CSPImgSrc, CSPStyleSrc} {
			if errs := ValidateCSPList(list, []string{value}); len(errs) != 0 {
				t.Errorf("host %q must be accepted, got %v", value, errs)
			}
		}
	}
}

// style_src accepts a quoted sha256, sha384 or sha512 source, padded or not, and
// nothing that only looks like one. #426
func TestValidateCSPList_Hashes(t *testing.T) {
	t.Parallel()

	unpadded := func(v, padding string) string { return strings.TrimSuffix(v, padding+"'") + "'" }
	digest256 := strings.TrimSuffix(strings.TrimPrefix(testSHA256, "'sha256-"), "='")

	for _, value := range []string{testSHA256, unpadded(testSHA256, "="), testSHA384, testSHA512, unpadded(testSHA512, "==")} {
		if errs := ValidateCSPList(CSPStyleSrc, []string{"'self'", value}); len(errs) != 0 {
			t.Errorf("%s must be accepted, got %v", value, errs)
		}
		for _, list := range []CSPList{CSPImgSrc, CSPFontSrc} {
			if errs := ValidateCSPList(list, []string{"'self'", value}); len(errs) != 1 {
				t.Errorf("%s: %s must be refused, got %v", list.field(), value, errs)
			}
		}
	}

	const oneSource = "source 1 must be a single source, without spaces, commas or semicolons. In site.yaml, write each source as its own list item. In the environment variable, put a comma between sources"
	for _, tc := range []struct{ name, value, want string }{
		{"sha256 with ==", "'sha256-" + digest256 + "=='", notAHashMessage},
		{"sha384 with =", strings.TrimSuffix(testSHA384, "'") + "='", notAHashMessage},
		{"sha512 with one =", unpadded(testSHA512, "="), notAHashMessage},
		{"one character short", "'sha256-" + digest256[1:] + "='", notAHashMessage},
		{"one character more", "'sha256-A" + digest256 + "='", notAHashMessage},
		{"base64url", "'sha256-" + strings.NewReplacer("+", "-", "/", "_").Replace(digest256) + "='", notAHashMessage},
		{"upper-case name", "'SHA256-" + digest256 + "='", notAHashMessage},
		{"name of another length", "'sha512-" + digest256 + "='", notAHashMessage},
		{"no quotes", strings.Trim(testSHA256, "'"), hashQuotesMessage},
		{"no closing quote", strings.TrimSuffix(testSHA256, "'"), hashQuotesMessage},
		{"no opening quote", strings.TrimPrefix(testSHA256, "'"), hashQuotesMessage},
		{"text after the quote", testSHA256 + "x", hashQuotesMessage},
		{"text before the quote", "x" + testSHA256, "source 1 contains a character that is not allowed, such as a double quote, a question mark or a letter outside ASCII. Use a form such as https://images.example.com"},
		{"two hashes in one item", testSHA256 + " " + testSHA384, oneSource},
		{"a hash and a host in one item", testSHA256 + " https://styles.example.com", oneSource},
		{"a directive inside the quotes", strings.TrimSuffix(testSHA256, "'") + "; script-src *'", oneSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errs := ValidateCSPList(CSPStyleSrc, []string{tc.value})
			if len(errs) != 1 || errs[0].Message != tc.want {
				t.Errorf("value %q: errors = %v, want %q", tc.value, errs, tc.want)
			}
		})
	}

	// 'unsafe-inline' and a hash do not go together; each of them goes with a host.
	errs := ValidateCSPList(CSPStyleSrc, []string{"'self'", testSHA256, "'unsafe-inline'"})
	if len(errs) != 1 || errs[0].Message != hashAndInline {
		t.Errorf("hash and 'unsafe-inline': errors = %v, want %q", errs, hashAndInline)
	}
	for _, values := range [][]string{
		{testSHA256},
		{testSHA256, testSHA384, "https://styles.example.com"},
		{"'unsafe-inline'", "https://styles.example.com"},
	} {
		if errs := ValidateCSPList(CSPStyleSrc, values); len(errs) != 0 {
			t.Errorf("%q must be accepted, got %v", values, errs)
		}
	}
}

// Every keyword against all three lists. The matrix is what pins the vocabulary:
// a list that starts accepting a keyword it should refuse, such as
// 'unsafe-inline' for images or 'none' for styles, fails its row; and a keyword
// that is quietly dropped from a list fails the accepting row.
func TestValidateCSPList_Keywords(t *testing.T) {
	t.Parallel()

	const (
		imgKeywordMsg   = "source 1 is not a keyword that this list accepts. Use 'self', a scheme such as https:, or a host such as https://images.example.com"
		styleKeywordMsg = "source 1 is not a keyword that this list accepts. Use 'self', 'unsafe-inline', or a host such as https://styles.example.com"
		noneInStyleMsg  = "'none' would block the site's own stylesheet. Use 'self'"
	)

	cases := []struct {
		value string
		img   string // "" means accepted
		font  string
		style string
	}{
		{"'self'", "", "", ""},
		{"'none'", "", "", noneInStyleMsg},
		{"'unsafe-inline'", imgKeywordMsg, imgKeywordMsg, ""},
		{"'unsafe-eval'", imgKeywordMsg, imgKeywordMsg, styleKeywordMsg},
		{"'unsafe-hashes'", imgKeywordMsg, imgKeywordMsg, styleKeywordMsg},
		{"'strict-dynamic'", imgKeywordMsg, imgKeywordMsg, styleKeywordMsg},
		{"'SELF'", imgKeywordMsg, imgKeywordMsg, styleKeywordMsg},
	}

	for _, tc := range cases {
		for _, list := range []struct {
			name string
			list CSPList
			want string
		}{
			{"img_src", CSPImgSrc, tc.img},
			{"font_src", CSPFontSrc, tc.font},
			{"style_src", CSPStyleSrc, tc.style},
		} {
			name := tc.value + "/" + list.name
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				errs := ValidateCSPList(list.list, []string{tc.value})
				if list.want == "" {
					if len(errs) != 0 {
						t.Fatalf("%q in %s must be accepted, got %v", tc.value, list.name, errs)
					}
					return
				}
				if len(errs) != 1 {
					t.Fatalf("%q in %s: expected one error, got %v", tc.value, list.name, errs)
				}
				if errs[0].Message != list.want {
					t.Errorf("%q in %s: message = %q, want %q", tc.value, list.name, errs[0].Message, list.want)
				}
			})
		}
	}
}

// The grammar, as refused and accepted. Both tables come from the engineer's
// review of the parser, and every refused row asserts its message: a refusal that
// names the wrong cause sends an operator to the wrong fix.
func TestValidateCSPList_Grammar(t *testing.T) {
	t.Parallel()

	const (
		underscoreMsg = "source 1 has an underscore in its host, and browsers ignore such a source. Use a wildcard for that part, such as https://*.example.com"
		starPathMsg   = "source 1 has a * in its path, which browsers do not read as a wildcard. To allow a folder, end the path with /, such as https://images.example.com/photos/"
		portMsg       = "source 1 has a port that does not exist. Use a number from 1 to 65535, or leave the port out"
		genericMsg    = "source 1 is not a valid source. Use a scheme such as https:, or a host such as https://images.example.com"
	)

	refused := []struct{ value, want string }{
		// A host character a browser ignores.
		{"https://my_bucket.x.com", underscoreMsg},
		{"https://a_b.x", underscoreMsg},
		// A "*" in a path, which a browser reads literally.
		{"https://a.x/img/*", starPathMsg},
		{"https://a.x/*", starPathMsg},
		// A port that cannot exist.
		{"https://a.x:99999", portMsg},
		{"https://a.x:0", portMsg},
		// Dot segments, which a browser resolves before matching.
		{"https://a.x/a/../b", genericMsg},
		{"https://a.x/%2e%2e/b", genericMsg},
		// Not a valid escape, a trailing dot, a scheme nobody uses, and an
		// address that only looks like IPv4.
		{"https://a.x/%zz", genericMsg},
		{"https://a.x.", genericMsg},
		{"https://10.0.0", genericMsg},
		{"*.10.0.0.1", genericMsg},
		// Today's refusals, kept: the anchors of the pattern.
		{"https//cdn.x.com", genericMsg},
		{"https:/cdn.x.com", genericMsg},
		{"//cdn.x.com", genericMsg},
		{"https://a.x:abc", genericMsg},
		{"https://a.x/x//y", genericMsg},
		{"data:image/png", genericMsg},
		{"cdn/img", genericMsg},
	}
	for _, tc := range refused {
		for _, list := range []struct {
			name string
			list CSPList
		}{{"img_src", CSPImgSrc}, {"style_src", CSPStyleSrc}} {
			// The generic message names an image host in both lists; the three
			// specific messages are the same for every list.
			t.Run(tc.value+"/"+list.name, func(t *testing.T) {
				t.Parallel()
				errs := ValidateCSPList(list.list, []string{tc.value})
				if len(errs) != 1 {
					t.Fatalf("value %q in %s: expected one error, got %v", tc.value, list.name, errs)
				}
				if errs[0].Message != tc.want {
					t.Errorf("value %q in %s: message = %q, want %q", tc.value, list.name, errs[0].Message, tc.want)
				}
			})
		}
	}

	accepted := []string{
		"HTTPS:", "data:", "blob:", "http:",
		"*", "*:443", "*:*", "*/a.png",
		"https://*.x.com", "https://*:8443",
		"localhost:8080", "http://192.168.1.5:9000",
		"https://a.x/my_bucket/", "https://a.x/a%2cb.png", "https://sha256-cdn.x.com",
		"https://a.x/photos", // one file, not a folder: accepted on purpose
	}
	for _, value := range accepted {
		for _, list := range []struct {
			name string
			list CSPList
		}{{"img_src", CSPImgSrc}, {"style_src", CSPStyleSrc}} {
			t.Run("accept "+value+"/"+list.name, func(t *testing.T) {
				t.Parallel()
				if errs := ValidateCSPList(list.list, []string{value}); len(errs) != 0 {
					t.Errorf("value %q in %s must be accepted, got %v", value, list.name, errs)
				}
			})
		}
	}
}

// A scheme that is not one of the four is refused with the scheme message whether
// it is written on its own (cdn.x:) or before "://" (htps://, ws://, ftp://).
// The second form is the typo and the wrong-protocol mistake an operator makes.
func TestValidateCSPList_SchemeBeforeSlashes(t *testing.T) {
	t.Parallel()

	imgMsg := "source 1 is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://images.example.com"
	styleMsg := "source 1 is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://styles.example.com"

	for _, value := range []string{"htps://a.example", "ws://a.example", "ftp://a.example", "javascript://a.example"} {
		for _, list := range []struct {
			name string
			list CSPList
			want string
		}{
			{"img_src", CSPImgSrc, imgMsg},
			{"font_src", CSPFontSrc, imgMsg},
			{"style_src", CSPStyleSrc, styleMsg},
		} {
			t.Run(value+"/"+list.name, func(t *testing.T) {
				t.Parallel()
				errs := ValidateCSPList(list.list, []string{value})
				if len(errs) != 1 {
					t.Fatalf("value %q in %s: expected one error, got %v", value, list.name, errs)
				}
				if errs[0].Message != list.want {
					t.Errorf("value %q in %s: message = %q, want %q", value, list.name, errs[0].Message, list.want)
				}
			})
		}
	}

	// The four accepted schemes, before "://" and on their own, stay accepted.
	for _, value := range []string{"https://a.example", "http://a.example", "https:", "http:", "data:", "blob:"} {
		if errs := ValidateCSPList(CSPImgSrc, []string{value}); len(errs) != 0 {
			t.Errorf("value %q must be accepted, got %v", value, errs)
		}
	}
}

// A scheme source that is not one of the four gets a message that names the four.
// The style list points at a stylesheet host, the image list at an image host.
func TestValidateCSPList_UnknownScheme(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value string
		list  CSPList
		want  string
	}{
		{"htps:", CSPImgSrc, "source 1 is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://images.example.com"},
		{"javascript:", CSPImgSrc, "source 1 is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://images.example.com"},
		{"cdn.x:", CSPFontSrc, "source 1 is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://images.example.com"},
		{"ws:", CSPImgSrc, "source 1 is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://images.example.com"},
		{"htps:", CSPStyleSrc, "source 1 is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://styles.example.com"},
		{"javascript:", CSPStyleSrc, "source 1 is not a scheme that this list accepts. Use https:, http:, data: or blob:, or a host such as https://styles.example.com"},
		// self:, none: and unsafe-inline: are keyword typos, not schemes.
		{"self:", CSPImgSrc, "source 1 must be written 'self', with the single quotes. YAML and shells remove them unless double quotes go around the value"},
		{"self:", CSPStyleSrc, "source 1 must be written 'self', with the single quotes. YAML and shells remove them unless double quotes go around the value"},
		{"none:", CSPStyleSrc, "source 1 is not a keyword that this list accepts. Use 'self', 'unsafe-inline', or a host such as https://styles.example.com"},
		{"unsafe-inline:", CSPImgSrc, "source 1 is not a keyword that this list accepts. Use 'self', a scheme such as https:, or a host such as https://images.example.com"},
		{"unsafe-inline:", CSPStyleSrc, "source 1 must be written 'unsafe-inline', with the single quotes. YAML and shells remove them unless double quotes go around the value"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Parallel()
			errs := ValidateCSPList(tc.list, []string{tc.value})
			if len(errs) != 1 {
				t.Fatalf("value %q: expected one error, got %v", tc.value, errs)
			}
			if errs[0].Message != tc.want {
				t.Errorf("value %q: message = %q, want %q", tc.value, errs[0].Message, tc.want)
			}
		})
	}
}

// A refused value must never come back in a message or in FieldError.Value, so
// the check runs on every refused value that is not fixed vocabulary. The
// vocabulary exception is the keyword or scheme a message quotes on purpose.
func TestValidateCSPList_NoEcho(t *testing.T) {
	t.Parallel()

	refused := []string{
		"https://my_bucket.x.com", "https://a.x/img/*", "https://a.x:99999",
		"https://a.x/a/../b", "https://a.x/%zz", "https://a.x.", "ws://a.x",
		"https://10.0.0", "*.10.0.0.1", "https//cdn.x.com", "https:/cdn.x.com",
		"//cdn.x.com", "https://a.x:abc", "https://a.x/x//y", "data:image/png",
		"cdn/img", "example", "https://a.x:70000/deep/path",
		"htps:", "javascript:", "cdn.x:", "ws:", "'strict-dynamic'", "'SELF'",
		"'unsafe-eval'", "sha256-abc=", "'sha256-abc='", "'nonce-abc=='", "'self',https:",
		"https://a.x data:", "https://a.x;script-src", "",
	}
	for _, value := range refused {
		for _, list := range []CSPList{CSPImgSrc, CSPFontSrc, CSPStyleSrc} {
			errs := ValidateCSPList(list, []string{value})
			if len(errs) == 0 {
				t.Fatalf("value %q: expected a refusal", value)
			}
			for _, e := range errs {
				if value != "" && messageEchoes(e.Message, value) {
					t.Errorf("value %q: message %q repeats the refused value", value, e.Message)
				}
				if s, ok := e.Value.(string); ok {
					t.Errorf("value %q: FieldError.Value is a string (%q), not a position", value, s)
				}
			}
		}
	}
}

// messageEchoes reports whether a message repeats v as a whole token. A plain
// substring test is too strict: "example" is a substring of the host every
// generic message names on purpose.
func messageEchoes(message, v string) bool {
	re := regexp.MustCompile(`(^|[^A-Za-z0-9._~%@:+*/-])` + regexp.QuoteMeta(v) + `([^A-Za-z0-9._~%@:*/-]|$)`)
	return re.MatchString(message)
}

// The combined size limit is a byte count, so the two sides of 1536 are pinned as
// literals rather than computed: an off-by-one, or a count that forgets the
// separating spaces, fails here.
func TestValidateCSPList_SizeLimitLiterals(t *testing.T) {
	t.Parallel()

	img := func(ns ...int) []string {
		out := make([]string, len(ns))
		for i, n := range ns {
			tag := string(rune('a' + i))
			out[i] = "https://" + tag + strings.Repeat("a", n-len("https://")-len(tag))
		}
		return out
	}
	// Images 255+255+255, style 'self', fonts 253+254+254: 1536 bytes together.
	atLimit := CSPConfig{ImgSrc: img(255, 255, 255), FontSrc: img(253, 254, 254), StyleSrc: []string{"'self'"}}
	if got := CSPSerializedBytes(atLimit); got != 1536 {
		t.Fatalf("fixture is %d bytes, want exactly 1536", got)
	}
	if errs := ValidateCSPSources(atLimit); len(errs) != 0 {
		t.Fatalf("1536 bytes must be accepted, got %v", errs)
	}

	// Fonts 254+254+254 is one byte more.
	over := CSPConfig{ImgSrc: img(255, 255, 255), FontSrc: img(254, 254, 254), StyleSrc: []string{"'self'"}}
	if got := CSPSerializedBytes(over); got != 1537 {
		t.Fatalf("fixture is %d bytes, want exactly 1537", got)
	}
	errs := ValidateCSPSources(over)
	if len(errs) != 1 || errs[0].Field != "server.csp" {
		t.Fatalf("1537 bytes must be refused with the size error, got %v", errs)
	}
}

// The startup hint has to agree with the validator about what "any host" means:
// both read parseCSPSource. A row that the validator refuses never reaches the
// header, so the hint is asked only about accepted values.
func TestAllowsAnyHost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value string
		want  bool
	}{
		// A host that is only "*" allows every host, whatever the port or path.
		{"*", true},
		{"*:443", true},
		{"*:*", true},
		{"*/a.png", true},
		{"https://*:8443", true},
		// A scheme source allows every host.
		{"HTTPS:", true},
		{"Https:", true},
		{"http:", true},
		{"HTTP:", true},
		// Restrictions.
		{"*.x.com", false},
		{"https://*.x.com", false},
		{"data:", false},
		{"blob:", false},
		{"'self'", false},
		{"https://images.x.com", false},
		{"https://*.com", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Parallel()
			cfg := CSPConfig{ImgSrc: []string{tc.value}, FontSrc: []string{"'self'"}, StyleSrc: []string{"'self'"}}
			if got := AllowsAnyHost(cfg); got != tc.want {
				t.Errorf("AllowsAnyHost(img_src %q) = %v, want %v", tc.value, got, tc.want)
			}
			// The same value in the font list behaves the same way.
			cfg = CSPConfig{ImgSrc: []string{"'self'"}, FontSrc: []string{tc.value}, StyleSrc: []string{"'self'"}}
			if got := AllowsAnyHost(cfg); got != tc.want {
				t.Errorf("AllowsAnyHost(font_src %q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}

	// style_src never gives the hint: the guide promises it for images and fonts.
	cfg := CSPConfig{ImgSrc: []string{"'self'"}, FontSrc: []string{"'self'"}, StyleSrc: []string{"'self'", "https:"}}
	if AllowsAnyHost(cfg) {
		t.Error("style_src must not produce the startup hint")
	}
}

// The 'none' next to another source row (check 11) carries the list length, not
// the values, and every other row carries the position.
func TestValidateCSPList_ErrorValueIsAPosition(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		values []string
	}{
		{"one entry", []string{"https://a.x:99999"}},
		{"'none' with another source", []string{"'none'", "'self'"}},
		{"too many", manyHosts(33)},
		{"empty list", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errs := ValidateCSPList(CSPImgSrc, tc.values)
			if len(errs) == 0 {
				t.Fatalf("expected a refusal for %v", tc.values)
			}
			for _, e := range errs {
				switch v := e.Value.(type) {
				case nil:
				case int:
					if v < 1 {
						t.Errorf("FieldError.Value = %d, want a position from 1", v)
					}
				default:
					t.Errorf("FieldError.Value is %T (%v), want an int or nil", e.Value, e.Value)
				}
			}
		})
	}

	// The size error carries the byte count, never the lists.
	entry := func(c string) string { return "https://" + strings.Repeat(c, 256-len("https://")) }
	over := CSPConfig{
		ImgSrc:   []string{entry("a"), entry("a")},
		FontSrc:  []string{entry("b"), entry("b")},
		StyleSrc: []string{entry("c"), entry("c")},
	}
	errs := ValidateCSPSources(over)
	if len(errs) != 1 {
		t.Fatalf("expected the size error, got %v", errs)
	}
	if _, ok := errs[0].Value.(int); !ok {
		t.Errorf("the size error should carry the byte count as an int, got %T", errs[0].Value)
	}
}

// manyHosts builds n distinct short hosts.
func manyHosts(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "https://h" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".x"
	}
	return out
}

// parseCSPSource is the one reader of a source, so its own rules are pinned
// directly: the validator's loose checks give the good messages, and this is what
// proves the parser behind them agrees.
func TestParseCSPSource(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value string
		ok    bool
		src   cspSource
	}{
		{"https://a.x", true, cspSource{"https", "a.x", "", ""}},
		{"https://a.x:8443/img", true, cspSource{"https", "a.x", "8443", "/img"}},
		{"a.x", true, cspSource{"", "a.x", "", ""}},
		{"*", true, cspSource{"", "*", "", ""}},
		{"*:*", true, cspSource{"", "*", "*", ""}},
		{"https:", true, cspSource{scheme: "https"}},
		{"HTTPS:", true, cspSource{scheme: "https"}},
		{"data:", true, cspSource{scheme: "data"}},
		{"blob:", true, cspSource{scheme: "blob"}},
		// Port range, at the boundary and one past it.
		{"https://a.x:1", true, cspSource{"https", "a.x", "1", ""}},
		{"https://a.x:65535", true, cspSource{"https", "a.x", "65535", ""}},
		{"https://a.x:65536", false, cspSource{"https", "a.x", "65536", ""}},
		{"https://a.x:0", false, cspSource{"https", "a.x", "0", ""}},
		// A bare word, and an address that only looks like IPv4.
		{"cdn", false, cspSource{"", "cdn", "", ""}},
		{"https://10.0.0", false, cspSource{"https", "10.0.0", "", ""}},
		{"http://192.168.1.5", true, cspSource{"http", "192.168.1.5", "", ""}},
		// Schemes nobody uses, and a stray colon.
		{"ws:", false, cspSource{scheme: "ws"}},
		{"cdn.x:", false, cspSource{scheme: "cdn.x"}},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Parallel()
			got, ok := parseCSPSource(tc.value)
			if ok != tc.ok {
				t.Fatalf("parseCSPSource(%q) ok = %v, want %v (got %#v)", tc.value, ok, tc.ok, got)
			}
			if ok && got != tc.src {
				t.Errorf("parseCSPSource(%q) = %#v, want %#v", tc.value, got, tc.src)
			}
		})
	}
}
