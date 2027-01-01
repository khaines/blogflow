package config

import (
	"bytes"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

// Typed fields differ from their defaults, and strings and lists are non-empty.
const emptyEnvYAML = `
site: {title: t, description: d, base_url: "https://example.com", homepage: "page:about"}
content: {posts_dir: p, pages_dir: q}
server: {port: 9001, ops_port: 9002, ops_host: 127.0.0.1, metrics_port: 9002, private_health: true, metrics_public: true,
  read_timeout: 7s, write_timeout: 8s, idle_timeout: 9s, tls_terminated: true, hsts_max_age: 100,
  csp: {img_src: ["'self'"], font_src: ["'self'"], style_src: ["'self'"]}}
cache: {enabled: false}
feed: {type: rss}
sync: {strategy: poll, poll_interval: 5m, repo: "https://example.com/r.git", branch: live, clone_depth: 5,
  allow_insecure_repo: true, sparse_dirs: [posts], webhook: {rate_limit: 50, allowed_ips: [203.0.113.10]}}
`

func loadYAML(yaml string, opts ...LoaderOption) (*Config, error) {
	return NewLoader(fstest.MapFS{"site.yaml": &fstest.MapFile{Data: []byte(yaml)}}, opts...).Load()
}

func unsetenv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "") // restores the old value after the test
	_ = os.Unsetenv(name)
}

func TestEmptyEnvVarClasses(t *testing.T) {
	// The class of every variable that is set but empty; see unsetWhenEmpty. The
	// WEBHOOK_SECRET row is trivially true: no site.yaml key, and envfile skips it.
	classes := map[string]string{
		"unset": "CACHE_ENABLED SERVER_HSTS_MAX_AGE SERVER_IDLE_TIMEOUT SERVER_METRICS_PORT SERVER_METRICS_PUBLIC " +
			"SERVER_OPS_PORT SERVER_PORT SERVER_PRIVATE_HEALTH SERVER_READ_TIMEOUT SERVER_TLS_TERMINATED " +
			"SERVER_WRITE_TIMEOUT SYNC_ALLOW_INSECURE_REPO SYNC_BRANCH SYNC_CLONE_DEPTH SYNC_POLL_INTERVAL " +
			"SYNC_SPARSE_DIRS SYNC_WEBHOOK_RATE_LIMIT WEBHOOK_SECRET",
		"refused": "SERVER_CROSS_ORIGIN_RESOURCE_POLICY SERVER_OPS_HOST SERVER_CSP_FONT_SRC SERVER_CSP_IMG_SRC SERVER_CSP_STYLE_SRC SYNC_WEBHOOK_ALLOWED_IPS",
		"value": "CONTENT_PAGES_DIR CONTENT_POSTS_DIR FEED_TYPE SITE_BASE_URL SITE_DESCRIPTION " +
			"SITE_HOMEPAGE SITE_TITLE SYNC_REPO SYNC_STRATEGY",
	}
	seen := map[string]string{}
	for class, names := range classes {
		for _, short := range strings.Fields(names) {
			name := "BLOGFLOW_" + short
			seen[name] = class
			if want := class == "unset" && short != "WEBHOOK_SECRET"; unsetWhenEmpty[name] != want {
				t.Errorf("unsetWhenEmpty[%s] = %t, class %q", name, !want, class)
			}
			t.Run(name, func(t *testing.T) { checkEmptyClass(t, name, class) })
		}
	}
	for name := range envMap {
		if seen[name] == "" {
			t.Errorf("%s has no row: state its class", name)
		}
	}
	for name := range unsetWhenEmpty {
		if seen[name] != "unset" {
			t.Errorf("%s is in unsetWhenEmpty without an unset row", name)
		}
	}
}

func checkEmptyClass(t *testing.T, name, class string) {
	yaml := emptyEnvYAML
	if class == "refused" {
		yaml = strings.Replace(yaml, "strategy: poll", "strategy: webhook", 1)
		t.Setenv("BLOGFLOW_WEBHOOK_SECRET", strings.Repeat("s", 32))
	}
	unsetenv(t, name)
	want, err := loadYAML(yaml)
	fresh, freshErr := loadYAML(yaml)
	if err != nil || freshErr != nil {
		t.Fatalf("variable not set: %v, %v", err, freshErr)
	}
	t.Setenv(name, "")
	switch class {
	case "unset":
		if got, err := loadYAML(yaml); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("empty differs from not set: err=%v\n got %+v\nwant %+v", err, got, want)
		}
	case "refused":
		if _, err := loadYAML(yaml); err == nil {
			t.Error("empty was not refused")
		}
	case "value":
		_, _, err := applyEnvOverrides(fresh, slog.New(discardHandler{}))
		if err != nil || reflect.DeepEqual(fresh, want) {
			t.Errorf("empty did not replace the value: err=%v", err)
		}
	}
}

// A setter that parses its value must treat an empty one as not set.
func TestEmptyEnvVarTypedSettersAreListed(t *testing.T) {
	for name, setter := range envMap {
		if setter(Default(), "junk!") != nil && !unsetWhenEmpty[name] {
			t.Errorf("%s refuses junk but is not in unsetWhenEmpty", name)
		}
	}
}

const (
	allowedIPsVar     = "BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS"
	allowedIPsRefusal = "env var BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS is set but lists no addresses. " +
		"Remove it to use sync.webhook.allowed_ips from site.yaml, or give it a value. " +
		"If you remove it and BlogFlow finds no list in site.yaml, it accepts signed deliveries from every address"
)

func TestWebhookAllowedIPsEnvWithoutAddressIsRefused(t *testing.T) {
	t.Setenv("BLOGFLOW_WEBHOOK_SECRET", strings.Repeat("s", 32))
	const list = "sync:\n  webhook:\n    allowed_ips: [192.0.2.10]\n"
	for _, value := range []string{"", ",", " , "} {
		for _, fromEnv := range []bool{false, true} {
			for _, yaml := range []string{list, "sync:\n  branch: main\n"} {
				t.Setenv(allowedIPsVar, value)
				if fromEnv {
					t.Setenv("BLOGFLOW_SYNC_STRATEGY", "webhook")
				} else {
					unsetenv(t, "BLOGFLOW_SYNC_STRATEGY")
					yaml += "  strategy: webhook\n"
				}
				var logs bytes.Buffer
				_, err := loadYAML(yaml, WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
				if err == nil || err.Error() != allowedIPsRefusal {
					t.Errorf("value %q, fromEnv %t, yaml %q: err = %v", value, fromEnv, yaml, err)
				}
				if strings.Contains(logs.String(), "enforcement is disabled") {
					t.Errorf("value %q: warned before refusing:\n%s", value, logs.String())
				}
			}
		}
	}
	// Controls: a value loads, and without the variable the site.yaml list, or none, stays.
	t.Setenv("BLOGFLOW_SYNC_STRATEGY", "webhook")
	for _, c := range [][3]string{{"203.0.113.10", list, "203.0.113.10"}, {"", list, "192.0.2.10"}, {"", "", ""}} { // variable ("" = not set), yaml, list
		t.Setenv(allowedIPsVar, c[0])
		if c[0] == "" {
			unsetenv(t, allowedIPsVar)
		}
		if cfg, err := loadYAML(c[1]); err != nil || strings.Join(cfg.Sync.Webhook.AllowedIPs, ",") != c[2] {
			t.Errorf("variable %q, yaml %q: err = %v", c[0], c[1], err)
		}
	}
}

func TestWebhookAllowedIPsEmptyEnvRefusesReload(t *testing.T) {
	t.Setenv("BLOGFLOW_WEBHOOK_SECRET", strings.Repeat("s", 32))
	t.Setenv(allowedIPsVar, "")
	file := &fstest.MapFile{Data: []byte("site: {title: old}\n")}
	loader := NewLoader(fstest.MapFS{"site.yaml": file})
	if _, err := loader.Load(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	loader.OnChange(func(*Config) { calls++ })

	file.Data = []byte("site: {title: new}\nsync: {strategy: webhook}\n")
	if _, err := loader.Reload(); err == nil || err.Error() != allowedIPsRefusal {
		t.Fatalf("reload to webhook: err = %v", err)
	}
	if got := loader.Get(); got.Site.Title != "old" || got.Sync.Strategy != "watch" || calls != 0 {
		t.Errorf("refused reload changed state: %q, %q, callbacks %d", got.Site.Title, got.Sync.Strategy, calls)
	}

	file.Data = []byte("site: {title: new}\n")
	if _, err := loader.Reload(); err != nil || loader.Get().Site.Title != "new" || calls != 1 {
		t.Errorf("corrected reload: err = %v, callbacks %d", err, calls)
	}
}

func TestEmptyEnvVarsIgnoredLog(t *testing.T) {
	var logs bytes.Buffer
	load := func() string {
		logs.Reset()
		if _, err := loadYAML("", WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))); err != nil {
			t.Fatal(err)
		}
		return logs.String()
	}
	t.Setenv("BLOGFLOW_SITE_TITLE", "x")
	if got := load(); strings.Contains(got, "empty env vars ignored") {
		t.Errorf("line logged with nothing ignored:\n%s", got)
	}
	t.Setenv("BLOGFLOW_SERVER_OPS_PORT", "")
	t.Setenv("BLOGFLOW_CACHE_ENABLED", "")
	got := load()
	for _, want := range []string{
		`level=WARN msg="empty env vars ignored" count=2 vars="[BLOGFLOW_CACHE_ENABLED BLOGFLOW_SERVER_OPS_PORT]" hint=`,
		`msg="env var overrides applied" count=1 vars=[BLOGFLOW_SITE_TITLE]`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %s:\n%s", want, got)
		}
	}
}

// The two sync variables join the ignored list by name, in the sorted order the
// log line prints. Separate from TestEmptyEnvVarsIgnoredLog so the pinned pair
// there stays as it is.
func TestEmptySyncVarsNamedInIgnoredLog(t *testing.T) {
	var logs bytes.Buffer
	t.Setenv("BLOGFLOW_SYNC_BRANCH", "")
	t.Setenv("BLOGFLOW_SYNC_SPARSE_DIRS", "")
	if _, err := loadYAML("", WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))); err != nil {
		t.Fatal(err)
	}
	want := `level=WARN msg="empty env vars ignored" count=2 vars="[BLOGFLOW_SYNC_BRANCH BLOGFLOW_SYNC_SPARSE_DIRS]" hint=`
	if got := logs.String(); !strings.Contains(got, want) {
		t.Errorf("log lacks %s:\n%s", want, got)
	}
}

// A value that names no directory is refused, not a silent full checkout: the
// empty variable counts as not set, and a value of only spaces or commas, of
// only dot forms, or holding an absolute or traversing entry stops the load.
// The error names the variable, the class of the refusal and both remedies.
// Entries that name a directory are stored cleaned, even when they mix with
// dropped ones.
func TestSyncSparseDirsWhitespaceValueIsRefused(t *testing.T) {
	const yaml = "sync: {sparse_dirs: [posts]}\n"
	const remedy = "Remove it to use sync.sparse_dirs from site.yaml, or give it a value"
	// Each refused value states the class of its refusal, so a swapped error
	// message fails too.
	refused := []struct{ value, phrase string }{
		// No directory names remain after the normalization.
		{" ", "lists no directories"},
		{",", "lists no directories"},
		{" , ", "lists no directories"},
		{".", "lists no directories"},
		{"./", "lists no directories"},
		{"./.", "lists no directories"},
		{"posts/..", "lists no directories"},
		{",., ", "lists no directories"},
		// An absolute or path-traversing entry.
		{"/", "absolute or leaves the repository"},
		{"../etc", "absolute or leaves the repository"},
		{"posts,/etc/passwd", "absolute or leaves the repository"},
		{"posts,../../x", "absolute or leaves the repository"},
	}
	for _, c := range refused {
		t.Setenv("BLOGFLOW_SYNC_SPARSE_DIRS", c.value)
		_, err := loadYAML(yaml)
		if err == nil {
			t.Errorf("value %q: accepted, want refused", c.value)
			continue
		}
		for _, want := range []string{"BLOGFLOW_SYNC_SPARSE_DIRS", remedy, c.phrase, "BlogFlow checks out the whole repository"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("value %q: err lacks %q: %v", c.value, want, err)
			}
		}
	}
	// Controls: a real list replaces the site.yaml value, entries that name a
	// directory are stored cleaned, and the empty variable keeps the value.
	for _, c := range [][2]string{
		{"posts,pages", "posts,pages"},
		{"posts,.", "posts"},
		{"posts/", "posts"},
		{"./posts", "posts"},
		{"a/../posts", "posts"},
		{"", "posts"},
	} {
		t.Setenv("BLOGFLOW_SYNC_SPARSE_DIRS", c[0])
		cfg, err := loadYAML(yaml)
		if err != nil {
			t.Errorf("value %q: err = %v", c[0], err)
			continue
		}
		if got := strings.Join(cfg.Sync.SparseDirs, ","); got != c[1] {
			t.Errorf("value %q: got %q, want %q", c[0], got, c[1])
		}
	}
}
