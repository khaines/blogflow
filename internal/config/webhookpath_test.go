package config

import (
	"os"
	"strings"
	"testing"
)

// webhookConfig returns a config that passes every other webhook check, so a
// failure in these tests can only come from the path rule.
func webhookConfig(path string) *Config {
	cfg := Default()
	cfg.Sync.Strategy = "webhook"
	cfg.Sync.Webhook.Secret = "this-is-a-very-long-secret-that-is-at-least-32-bytes"
	cfg.Sync.Webhook.Path = path
	return cfg
}

// pathErrors returns the errors that name sync.webhook.path.
func pathErrors(err error) []FieldError {
	cfgErr, ok := err.(*ConfigError)
	if !ok {
		return nil
	}
	var out []FieldError
	for _, fe := range cfgErr.Errors {
		if fe.Field == "sync.webhook.path" {
			out = append(out, fe)
		}
	}
	return out
}

// With the webhook strategy, a path that reaches /metrics is refused, because the
// public listener answers that path with a 404 before any handler runs: a delivery
// there is never accepted, so the site would silently stop syncing. Every form the
// guard would block counts, whether or not metrics are published, because the
// operator's fix is a different path, not a public metrics endpoint.
// Neighbouring paths and every other strategy are untouched. #310 #355
func TestValidate_WebhookPathRefusedWhenItReachesMetrics(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		public   bool
		strategy string
		refused  bool
	}{
		{name: "exact", path: "/metrics", refused: true},
		{name: "trailing slash", path: "/metrics/", refused: true},
		{name: "double leading slash", path: "//metrics", refused: true},
		{name: "percent-encoded letter", path: "/%6Detrics", refused: true},
		{name: "encoded slash", path: "/metrics%2F", refused: true},
		{name: "metrics published too", path: "/metrics", public: true, refused: true},
		{name: "ordinary path", path: "/api/webhook"},
		{name: "prefix only", path: "/metrics-hook"},
		{name: "under metrics", path: "/metrics/hook"},
		{name: "suffix only", path: "/api/metrics"},
		{name: "watch strategy ignores the rule", path: "/metrics", strategy: "watch"},
		// Under the form rule an undecodable escape is refused as written: the
		// router would register it as a literal that no request path ever
		// matches, so no delivery would arrive. #503
		{name: "undecodable escape is checked as written", path: "/metr%zzics", refused: true},
		{name: "undecodable escape whose raw path still cleans to /metrics", path: "/metrics/%zz/..", refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := webhookConfig(tt.path)
			cfg.Server.MetricsPublic = tt.public
			if tt.strategy != "" {
				cfg.Sync.Strategy = tt.strategy
				if tt.strategy != "webhook" {
					cfg.Sync.Webhook.Secret = ""
				}
			}

			got := pathErrors(Validate(cfg))
			if tt.refused && len(got) == 0 {
				t.Fatalf("path %q was accepted, want refused", tt.path)
			}
			if !tt.refused && len(got) != 0 {
				t.Fatalf("path %q was refused with %v, want accepted", tt.path, got)
			}
			if tt.refused && len(got) != 1 {
				t.Fatalf("path %q: %d errors for sync.webhook.path, want exactly 1: %v", tt.path, len(got), got)
			}
		})
	}
}

// The whole message, so a rewording is a visible change: it names the setting, the
// path and what to do, and it does not mention publishing metrics — the fix is a
// different path, never a public /metrics. #355
//
// The first three rows pin the CHECK ORDER: a path that is both malformed and
// blocked takes the metrics message, because that message is the terminal and
// actionable one (fix the path, change the URL at the provider), while the form
// message would invite the operator to fix the form and be refused again. If the
// form check ever ran before the guard, these rows would carry the form message
// and fail here. #503
func TestValidate_WebhookPathMetricsErrorWording(t *testing.T) {
	want := "sync.webhook.path: must not be /metrics, which is reserved for metrics; " +
		"use another path, for example /api/webhook, and change the webhook URL at your Git provider too"
	for _, path := range []string{"/metrics", "//metrics", "/%6Detrics", "/metrics%2F"} {
		err := Validate(webhookConfig(path))
		if err == nil {
			t.Fatalf("expected a validation error for sync.webhook.path = %s", path)
		}
		got := pathErrors(err)
		if len(got) != 1 {
			t.Fatalf("%s: got %d errors for the field, want 1: %v", path, len(got), got)
		}
		if got[0].Error() != want {
			t.Errorf("%s: error message:\n got: %s\nwant: %s", path, got[0].Error(), want)
		}
		if strings.Contains(got[0].Message, "metrics_public") {
			t.Error("the message mentions metrics_public; publishing metrics must never look like the fix")
		}
	}
}

// The form message, so a rewording is a visible change: it states the allowed
// shape, gives an example and says what to do — and it never echoes the
// configured path, which can carry control characters or arbitrary text. The
// path below is invalid twice over (form and an embedded newline); the message
// must name neither. #503
func TestValidate_WebhookPathFormErrorWording(t *testing.T) {
	want := "sync.webhook.path: must be / or a path of segments of letters, digits, -, _, . and ~, " +
		"optionally ending in one {name} or {name...} wildcard whose name starts with a letter or _, " +
		"and may end in one trailing /; use another path, for example /api/webhook, " +
		"and change the webhook URL at your Git provider too"
	for _, path := range []string{"/hook{x}", "/hook{x}\nINJECTED"} {
		err := Validate(webhookConfig(path))
		if err == nil {
			t.Fatalf("expected a validation error for sync.webhook.path = %q", path)
		}
		got := pathErrors(err)
		if len(got) != 1 {
			t.Fatalf("got %d errors for the field, want 1: %v", len(got), got)
		}
		if got[0].Error() != want {
			t.Errorf("error message:\n got: %s\nwant: %s", got[0].Error(), want)
		}
		if strings.Contains(got[0].Message, "INJECTED") || strings.Contains(got[0].Message, path) {
			t.Error("the message echoes the configured path; it must state the rule without it")
		}
		if strings.Contains(got[0].Message, "metrics_public") {
			t.Error("the message mentions metrics_public; publishing metrics must never look like the fix")
		}
	}
}

// Every refused form of the rule, proved independently of the guard: these
// paths are not blocked public paths, so only the form check can refuse them.
// Each yields exactly one sync.webhook.path error, the form message. #503
func TestValidate_WebhookPathFormRefusals(t *testing.T) {
	want := "sync.webhook.path: must be / or a path of segments of letters, digits, -, _, . and ~, " +
		"optionally ending in one {name} or {name...} wildcard whose name starts with a letter or _, " +
		"and may end in one trailing /; use another path, for example /api/webhook, " +
		"and change the webhook URL at your Git provider too"
	refused := []string{
		"/hook{x}",       // a malformed wildcard panics the router's pattern parser
		"//hook",         // an empty segment
		"/hooks/../blog", // . and .. segments
		"/hook?a=1",      // a query is not part of a path
		"/hook%zz",       // an escape that does not decode
		"/healthz/{$}",   // {$} matches the bare trailing slash only
		"/a//b",
		"/a/./b",
		"/a/..",
		"/{1x}",        // a wildcard name may not start with a digit
		"/{-x}",        // a wildcard name may not hold a -
		"/{}",          // an empty wildcard name
		"/{$}",         // the trailing-slash literal is refused
		"/a/{x}/b",     // a wildcard that is not the last segment
		"/a/{x}/",      // a wildcard followed by a trailing slash
		"/{x}{y}",      // two braces in one segment
		"/a b",         // a space
		"/%2568ealthz", // percent-encoding: the guard and the router disagree on it
		"/healthz%3Fx",
		"/healthz%2F",
		"/hook+a", // a sub-delim in a segment
		"/hook:x",
		"/w\u00e9b", // a non-ASCII letter
	}
	for _, path := range refused {
		got := pathErrors(Validate(webhookConfig(path)))
		if len(got) != 1 {
			t.Errorf("path %q: got %d errors for sync.webhook.path, want 1: %v", path, len(got), got)
			continue
		}
		if got[0].Error() != want {
			t.Errorf("path %q: message:\n got: %s\nwant: %s", path, got[0].Error(), want)
		}
	}
	// And the accepted forms carry no path error at all: the rule is not too
	// narrow. The eight /.well-known forms of the security.txt route are here
	// too: they must keep starting and receiving deliveries.
	accepted := []string{
		"/", "/api/webhook", "/.well-known/", "/.well-known", "/.well-known/{x}",
		"/.well-known/{x...}", "/{x...}", "/.well-known/security.txt", "/static/security.txt",
		"/x/", "/a_b-c~d", "/hook.txt", "/{y}",
	}
	for _, path := range accepted {
		if got := pathErrors(Validate(webhookConfig(path))); len(got) != 0 {
			t.Errorf("path %q was refused: %v", path, got)
		}
	}
}

// The closure of the rule: an accepted value needs no decode and no clean
// except a trailing slash, so webhookPathAsGuardSees — decode, then clean —
// returns the configured value itself, minus at most one trailing slash. The
// validator, the guard and the router then all see the same string. #503
func TestWebhookPathFormOK_GuardSeesTheSameString(t *testing.T) {
	for _, p := range []string{
		"/", "/api/webhook", "/.well-known/", "/.well-known", "/.well-known/{x}",
		"/.well-known/{x...}", "/{x...}", "/.well-known/security.txt", "/static/security.txt",
		"/x/", "/a_b-c~d", "/hook.txt", "/{y}",
	} {
		if !webhookPathFormOK(p) {
			t.Fatalf("%q is not an accepted form; the table and webhookPathFormOK disagree", p)
		}
		want := p
		if p != "/" {
			want = strings.TrimSuffix(p, "/") // at most one trailing slash
		}
		if got := webhookPathAsGuardSees(p); got != want {
			t.Errorf("webhookPathAsGuardSees(%q) = %q, want %q", p, got, want)
		}
	}
}

// A reload that carries a refused path keeps the running configuration: the
// error is returned, Get() still holds the previous config, and no OnChange
// callback fires — the drift warner, deps.SetConfig and the content scan all
// hang off those callbacks. #503
func TestReload_RefusedWebhookPathKeepsRunningConfig(t *testing.T) {
	t.Setenv("BLOGFLOW_WEBHOOK_SECRET", "this-is-a-very-long-secret-that-is-at-least-32-bytes")
	dir := t.TempDir()
	writeYAML(t, dir, `sync:
  strategy: webhook
  webhook:
    path: "/api/webhook"
site:
  base_url: "http://localhost:8080"
`)
	loader := NewLoader(os.DirFS(dir))
	before, err := loader.Load()
	if err != nil {
		t.Fatalf("initial Load failed: %v", err)
	}

	var fired int
	loader.OnChange(func(*Config) { fired++ })

	writeYAML(t, dir, `sync:
  strategy: webhook
  webhook:
    path: "/hook{x}"
site:
  base_url: "http://localhost:8080"
`)
	if _, err := loader.Reload(); err == nil {
		t.Fatal("Reload accepted a refused webhook path, want an error")
	}
	if got := loader.Get().Sync.Webhook.Path; got != before.Sync.Webhook.Path {
		t.Errorf("Get() path = %q, want the running %q", got, before.Sync.Webhook.Path)
	}
	if fired != 0 {
		t.Errorf("%d OnChange callbacks fired for a refused reload, want 0", fired)
	}
}

// With private health the public listener answers the health paths with 404, so
// each is refused as a webhook path, in the form of the /metrics message. #424
func TestValidate_WebhookPathHealthErrorWording(t *testing.T) {
	for _, path := range []string{"/healthz", "/readyz", "/readyz/content"} {
		cfg := webhookConfig(path + "/")
		cfg.Server.PrivateHealth, cfg.Server.OpsPort = true, 9090
		got := pathErrors(Validate(cfg))
		want := "sync.webhook.path: must not be " + path + " while server.private_health is true, " +
			"because the public port answers that path with 404; use another path, for example /api/webhook, " +
			"and change the webhook URL at your Git provider too"
		if len(got) != 1 || got[0].Error() != want {
			t.Errorf("%s: errors = %v, want %s", path, got, want)
		}
	}
}

// A path without a leading slash is one error, not two: the reserved-path rule is
// an else-if on the shape check.
func TestValidate_WebhookPathWithoutLeadingSlashIsOneError(t *testing.T) {
	err := Validate(webhookConfig("api/webhook"))
	if err == nil {
		t.Fatal("expected a validation error for a path without a leading slash")
	}
	got := pathErrors(err)
	if len(got) != 1 {
		t.Fatalf("got %d errors for sync.webhook.path, want exactly 1: %v", len(got), got)
	}
	if got[0].Message != "must start with /" {
		t.Errorf("message = %q, want %q", got[0].Message, "must start with /")
	}
}

// webhookPathAsGuardSees is the one place that decides which path the guard will
// see, so the validator and the guard cannot disagree. A value that does not decode
// is compared as written — the check runs for every path, it is never skipped.
func TestWebhookPathAsGuardSees(t *testing.T) {
	tests := []struct{ configured, want string }{
		{"/metrics", "/metrics"},
		{"/metrics/", "/metrics"},
		{"//metrics", "/metrics"},
		{"///metrics//", "/metrics"},
		{"/%6Detrics", "/metrics"},
		{"/metrics%2F", "/metrics"},
		{"/metrics%2f", "/metrics"},
		{"/metrics%zz", "/metrics%zz"},
		{"/metrics/%zz/..", "/metrics"},
		{"/api/webhook", "/api/webhook"},
		{"/metrics/hook", "/metrics/hook"},
	}
	for _, tt := range tests {
		if got := webhookPathAsGuardSees(tt.configured); got != tt.want {
			t.Errorf("webhookPathAsGuardSees(%q) = %q, want %q", tt.configured, got, tt.want)
		}
	}
}
