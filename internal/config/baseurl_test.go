package config

import (
	"testing"
	"testing/fstest"
)

// TestLoad_KeepsBaseURLAsWritten pins that Load does not normalise base_url.
//
// Trimming a trailing slash in the configuration would help the links but break
// a theme that appends a file name to {{.Site.BaseURL}}: its link would then
// point at another host. The trailing slash is removed where a link is built, in
// internal/urlpath.Base, so the stored value stays exactly as the operator wrote
// it.
func TestLoad_KeepsBaseURLAsWritten(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		line string
		want string
	}{
		{"no trailing slash", "site: {title: \"T\", base_url: \"https://blog.test\"}", "https://blog.test"},
		{"one trailing slash", "site: {title: \"T\", base_url: \"https://blog.test/\"}", "https://blog.test/"},
		{"two trailing slashes", "site: {title: \"T\", base_url: \"https://blog.test//\"}", "https://blog.test//"},
		{"path prefix", "site: {title: \"T\", base_url: \"https://blog.test/blog/\"}", "https://blog.test/blog/"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfs := fstest.MapFS{"site.yaml": &fstest.MapFile{Data: []byte(tc.line + "\n")}}
			cfg, err := NewLoader(cfs).Load()
			if err != nil {
				t.Fatalf("Load() error: %v", err)
			}
			if cfg.Site.BaseURL != tc.want {
				t.Errorf("base_url = %q, want it unchanged as %q", cfg.Site.BaseURL, tc.want)
			}
		})
	}
}
