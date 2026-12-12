package config

import (
	"reflect"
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
    style_src: ["'self'", "'unsafe-inline'"]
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
	if want := []string{"'self'", "'unsafe-inline'"}; !reflect.DeepEqual(cfg.Server.CSP.StyleSrc, want) {
		t.Errorf("style_src = %#v, want %#v", cfg.Server.CSP.StyleSrc, want)
	}
}

func TestLoad_CSPEnvOverrides(t *testing.T) {
	t.Setenv("BLOGFLOW_SERVER_CSP_IMG_SRC", "'self', data:, https://images.example.com")
	t.Setenv("BLOGFLOW_SERVER_CSP_FONT_SRC", "'self'")
	t.Setenv("BLOGFLOW_SERVER_CSP_STYLE_SRC", "'self', 'unsafe-inline'")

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
	if want := []string{"'self'", "'unsafe-inline'"}; !reflect.DeepEqual(cfg.Server.CSP.StyleSrc, want) {
		t.Errorf("style_src = %#v, want %#v", cfg.Server.CSP.StyleSrc, want)
	}
}

func TestLoad_CSPEnvOverrideEmptyIsAnError(t *testing.T) {
	t.Setenv("BLOGFLOW_SERVER_CSP_IMG_SRC", " , ")
	if _, err := NewLoader(fstest.MapFS{}).Load(); err == nil {
		t.Fatal("expected an error for an env var that resolves to no sources")
	}
}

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
				c.Server.CSP.StyleSrc = []string{"https://" + strings.Repeat("a", 300) + ".example.com"}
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

func TestValidate_CSPAcceptsHostAndSchemeForms(t *testing.T) {
	t.Parallel()
	cfg := Default()
	cfg.Server.CSP.ImgSrc = []string{
		"'self'", "'none'", "data:", "blob:", "https:", "http://localhost:8080",
		"*.example.com", "https://images.example.com:8443/img", "*",
	}
	cfg.Server.CSP.FontSrc = []string{"'self'"}
	cfg.Server.CSP.StyleSrc = []string{"'self'", "'unsafe-inline'", "https://fonts.googleapis.com"}

	if err := Validate(cfg); err != nil {
		t.Errorf("expected these source expressions to validate, got: %v", err)
	}
}

func TestValidCSPSource(t *testing.T) {
	t.Parallel()
	valid := []string{
		"'self'", "'unsafe-inline'", "data:", "blob:", "https:", "*", "*.example.com",
		"https://images.example.com", "http://localhost:8080", "https://cdn.example.com/assets/",
	}
	invalid := []string{
		"", " ", "https: ", "https:;", "https:,", "https:\n", "'self'\t'unsafe-inline'",
		"https://exa mple.com", "https://example.com\"; x", strings.Repeat("a", maxCSPSourceBytes+1),
	}

	for _, s := range valid {
		if !ValidCSPSource(s) {
			t.Errorf("ValidCSPSource(%q) = false, want true", s)
		}
	}
	for _, s := range invalid {
		if ValidCSPSource(s) {
			t.Errorf("ValidCSPSource(%q) = true, want false", s)
		}
	}
}
