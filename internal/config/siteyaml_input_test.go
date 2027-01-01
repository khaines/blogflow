package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func loadSiteYAML(t *testing.T, data string) (*Config, error) {
	t.Helper()
	t.Setenv("BLOGFLOW_WEBHOOK_SECRET", strings.Repeat("s", 32))
	return NewLoader(fstest.MapFS{"site.yaml": {Data: []byte(data)}}).Load()
}

// loadSiteYAMLNoEnv loads without the webhook-secret variable, so a config
// that sets nothing stays exactly the defaults, down to the secret field the
// variable fills.
func loadSiteYAMLNoEnv(t *testing.T, data string) (*Config, error) {
	t.Helper()
	return NewLoader(fstest.MapFS{"site.yaml": {Data: []byte(data)}}).Load()
}

// A file that holds only comments holds no document: the defaults apply, as
// they do for an empty file.
func TestLoad_CommentsOnlyUsesDefaults(t *testing.T) {
	cfg, err := loadSiteYAMLNoEnv(t, "# just a comment\n# and another\n")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Errorf("comments-only file did not load the defaults: %+v", cfg)
	}
}

// A document that is empty is not a second document: it holds no setting, and
// a trailing "---" is a common shape. Each row asserts what was decoded.
func TestLoad_EmptyDocumentsAccepted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		yaml      string
		wantTitle string
	}{
		{"trailing ---", "site:\n  title: a\n---\n", "a"},
		{"two empty documents", "---\n---\n", Default().Site.Title},
		{"null document", "---\n~\n", Default().Site.Title},
		{"trailing dots", "site:\n  title: a\n...\n", "a"},
		{"comments after ---", "site:\n  title: a\n---\n# note\n", "a"},
		{"null document then end", "site:\n  title: a\n---\n~\n...\n", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadSiteYAML(t, tc.yaml)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if cfg.Site.Title != tc.wantTitle {
				t.Errorf("title = %q, want %q", cfg.Site.Title, tc.wantTitle)
			}
		})
	}
}

// Only a value that starts with * is read as an alias, and the parsed tree
// refuses aliases. Anchors and plain text are accepted; each row asserts the
// decoded value, not only that Load succeeded.
func TestLoad_AnchorsAndPlainAmpersandAccepted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		yaml      string
		wantTitle string
	}{
		{"plain & in a value", "site:\n  title: Q &A\n", "Q &A"},
		{"plain * in a value", "site:\n  title: Q *A\n", "Q *A"},
		{"anchor with no alias", "site:\n  title: &a Q\n", "Q"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadSiteYAML(t, tc.yaml)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if cfg.Site.Title != tc.wantTitle {
				t.Errorf("title = %q, want %q", cfg.Site.Title, tc.wantTitle)
			}
		})
	}
	// The flow shape the old byte scan missed: the anchor is accepted and the
	// list holds its one value.
	cfg, err := loadSiteYAML(t, "sync:\n  sparse_dirs: [&a posts]\n")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !slices.Equal(cfg.Sync.SparseDirs, []string{"posts"}) {
		t.Errorf("sparse_dirs = %v, want [posts]", cfg.Sync.SparseDirs)
	}
}

// A UTF-8 byte order mark is allowed and is stripped before the checks.
func TestLoad_UTF8BOMAccepted(t *testing.T) {
	cfg, err := loadSiteYAML(t, "\xef\xbb\xbfsite:\n  title: Q &A\n")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Site.Title != "Q &A" {
		t.Errorf("title = %q, want %q", cfg.Site.Title, "Q &A")
	}
}

// A file that holds only the mark holds no document: the defaults apply. This
// is its own test because the test above sets the webhook-secret variable,
// which the loader fills into the config.
func TestLoad_BOMOnlyUsesDefaults(t *testing.T) {
	cfg, err := loadSiteYAMLNoEnv(t, "\xef\xbb\xbf")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Errorf("BOM-only file did not load the defaults: %+v", cfg)
	}
}

// A second document of about 1 MB with thousands of repeated keys is refused
// like any other: it is decoded into a node tree only, never into typed
// values, so the duplicate-key cost that bounds the first document does not
// apply, and the file's 1 MB size limit bounds the tree.
func TestLoad_SecondDocumentOneMBRepeatedKeys(t *testing.T) {
	repeatedKey := strings.Repeat("k", 175) + ": 1\n" // 179 bytes
	data := "site:\n  title: a\n---\n" + strings.Repeat(repeatedKey, 5500)
	if len(data) > maxConfigFileSize {
		t.Fatalf("fixture is %d bytes, over the 1 MB limit", len(data))
	}
	start := time.Now()
	_, err := loadSiteYAML(t, data)
	t.Logf("refused a %d-byte second document holding 5,500 repeated keys in %s", len(data), time.Since(start))
	want := "parsing site.yaml: line 3" + secondDocLine
	if err == nil || err.Error() != want {
		t.Fatalf("Load() error = %v\nwant %s", err, want)
	}
}
