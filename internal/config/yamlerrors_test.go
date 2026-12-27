package config

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

// canary stands for text of site.yaml that must reach no error.
const canary = "canary9"

const (
	unknownHint = ": check its spelling and indentation, or remove it if this version of BlogFlow does not have it"
	aliasText   = ": YAML aliases (*name) are not allowed: write the value out in full"
	textRule    = " must be a single text: write it in quotes, on the same line as the setting"
	keyRule     = ": a key must be a plain name, not a list, a section or a {{ }} placeholder that was not filled in"
	listRule    = " must be a list of text values, such as [one, two]"
	numberRule  = " must be a whole number, without quotes"
	sectionRule = " must be a section: put its settings on the lines below it, indented"
	nearHint    = " (the cause can be above or below it): " + syntaxHint
	noLine      = "not valid YAML: look in line 1 first for a missing quote or bracket, a tab, or a value that needs quotes because it contains a colon followed by a space; if line 1 is correct, save the file as UTF-8 without control characters"
	cidrText    = ": invalid IP or CIDR: use an address such as 192.0.2.10 or a range such as 192.0.2.0/24 ([0] is the first entry)"
)

func TestLoad_SiteYAMLErrorsHoldNoValue(t *testing.T) {
	const parsing = "parsing site.yaml: "
	for _, tc := range []struct{ name, yaml, want string }{
		{"unknown key", "site:\n  canary9: 1\n", parsing + "line 2: unknown key under site" + unknownHint},
		{"unknown key, nested", "server:\n  csp:\n    canary9: 1\n", parsing + "line 3: unknown key under server.csp" + unknownHint},
		{"unknown key at the top", "canary9: 1\n", parsing + "line 1: unknown key at the top level" + unknownHint},
		{"a setting that has no key", "sync:\n  webhook:\n    \"-\": canary9\n", parsing + "line 3: unknown key under sync.webhook" + unknownHint},
		{"whole number", "server:\n  port: canary9\n", parsing + "line 2: server.port" + numberRule},
		{"large whole number", "sync:\n  webhook:\n    max_body_size: canary9\n", parsing + "line 3: sync.webhook.max_body_size" + numberRule},
		{"true or false", "search:\n  enabled: canary9\n", parsing + "line 2: search.enabled must be true or false, without quotes"},
		{"duration", "server:\n  read_timeout: canary9\n", parsing + "line 2: server.read_timeout must be a duration with a unit, such as 5s"},
		{"text", "site:\n  title: [canary9]\n", parsing + "line 2: site.title" + textRule},
		{"custom tag", "server:\n  port: !canary9 x\n", parsing + "line 2: server.port" + numberRule},
		{"core tag", "server:\n  port: !!int canary9\n", parsing + "line 2: server.port" + numberRule},
		{"list", "sync:\n  sparse_dirs: canary9\n", parsing + "line 2: sync.sparse_dirs" + listRule},
		{"item of a list", "sync:\n  sparse_dirs:\n    - a\n    - {canary9: 1}\n", parsing + "line 4: sync.sparse_dirs" + listRule},
		{"section", "server: canary9\n", parsing + "line 1: server" + sectionRule},
		{"no sections", "- canary9\n", parsing + "line 1: the file must contain sections such as site: and server:, with their settings indented below them"},
		{"an empty section and a null key", "site:\n~: canary9\nserver:\n  port: canary9\n", parsing + "line 4: server.port" + numberRule},
		{"key used twice", "site:\n  title: canary9\n  title: b\n", parsing + "line 3: this key is already used in line 2: keep one of them"},
		{"list as a key", "site:\n  ? [canary9]\n  : 1\n", parsing + "line 2" + keyRule},
		{"placeholder as a key", "site:\n  {{ .Values.canary9 }}: 1\n", parsing + "line 2" + keyRule},
		{"panic at the root", "{? {canary9: 1} : 2, <<: {}}\n", parsing + "line 1" + keyRule},
		{"panic in a section", "site:\n  ? {canary9: 1}\n  : 2\n  <<: {title: x}\n", parsing + "line 2" + keyRule},
		{"key inside a merged value", "site:\n  <<: {? [canary9] : 1}\n", parsing + unreadable},
		{"bad syntax", "site:\n  title: a: canary9\n", parsing + "not valid YAML near line 2" + nearHint},
		{"encoding", "site:\n  title: \x01canary9\n", parsing + noLine},
		{"unknown anchor", "site:\n  title: [*canary9]\n", parsing + "a value starts with *, which YAML reads as a reference to an anchor that does not exist: put quotes around the value"},
		{"merge of a text", "site:\n  <<: canary9\n", parsing + unreadable},
		{"alias past the byte scan", "sync:\n  sparse_dirs: [&canary9 posts,*canary9]\n", parsing + "line 2" + aliasText},
		{"%TAG", "%TAG !e! tag:canary9,2000:\n--- \nsite: {}\n", parsing + "a %TAG directive is not allowed: remove it"},
		{"too many keys", "site:\n" + strings.Repeat("  canary9: 1\n", 175), parsing + "too many keys, or one key too many times: keep only the settings of BlogFlow, each one once"},
		{"comments only", "# canary9\n", parsing + "the file holds only comments: add a setting, or empty the file to use the defaults"},
		{
			"more than five", strings.Repeat("canary9: 1\n", 1) + "a: 1\nb: 1\nc: 1\nd: 1\ne: 1\n",
			parsing + "line 1: unknown key at the top level" + unknownHint + "; line 2: unknown key at the top level" + unknownHint +
				"; line 3: unknown key at the top level" + unknownHint + "; line 4: unknown key at the top level" + unknownHint +
				"; line 5: unknown key at the top level" + unknownHint + "; and 1 more",
		},
		{"proxy address", "server:\n  trusted_proxy_cidrs: [canary9]\n", "config validation failed (1 errors): server.trusted_proxy_cidrs[0]" + cidrText},
		{
			"allowed address", "sync:\n  strategy: webhook\n  webhook:\n    allowed_ips: [canary9]\n",
			"config validation failed (1 errors): sync.webhook.allowed_ips[0]" + cidrText,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BLOGFLOW_WEBHOOK_SECRET", strings.Repeat("s", 32))
			_, err := NewLoader(fstest.MapFS{"site.yaml": {Data: []byte(tc.yaml)}}).Load()
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Load() error = %v\nwant          %s", err, tc.want)
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("error holds text of the file: %v", err)
			}
		})
	}
}

// Above 64 KiB a failed decode is not explained, because that needs too much memory.
func TestLoad_LargeFileIsNotExplained(t *testing.T) {
	const bad = "server:\n  port: canary9\n# "
	for size, want := range map[int]string{
		64 << 10: "parsing site.yaml: line 2: server.port" + numberRule,
		64<<10 + 1: "parsing site.yaml: cannot be read. BlogFlow names the line only in a file up to 64 KiB: " +
			"look for an unknown key, a key used twice, a value of the wrong kind, or text pasted in by mistake",
	} {
		data := bad + strings.Repeat("x", size-len(bad))
		_, err := NewLoader(fstest.MapFS{"site.yaml": {Data: []byte(data)}}).Load()
		if err == nil || err.Error() != want {
			t.Errorf("%d bytes: Load() error = %v\nwant %s", size, err, want)
		}
	}
}

// A setting of a new type needs its own rule.
func TestSettingRules_CoverEverySetting(t *testing.T) {
	var check func(typ reflect.Type, path string)
	check = func(typ reflect.Type, path string) {
		for i := range typ.NumField() {
			f := typ.Field(i)
			name := path + "." + f.Name
			switch {
			case f.Tag.Get("yaml") == "-":
			case f.Type.Kind() == reflect.Struct:
				check(f.Type, name)
			case settingRule(f.Type) == "":
				t.Errorf("%s: no rule for the type %s", name, f.Type)
			}
		}
	}
	check(reflect.TypeFor[Config](), "Config")
}
