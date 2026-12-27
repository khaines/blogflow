package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func loadLogged(t *testing.T, yaml string) string {
	t.Helper()
	var logs bytes.Buffer
	if _, err := loadYAML(yaml, WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))); err != nil {
		t.Fatalf("Load() = %v", err)
	}
	return logs.String()
}

func TestLoad_RetiredSettings(t *testing.T) {
	t.Setenv("BLOGFLOW_CACHE_ENABLED", "canary9")
	// All of this but theme.name stopped a start when the settings were validated.
	got := loadLogged(t, "cache: {enabled: canary9, ttl: 25h, max_entries: -1, nosuchkey: 1}\n"+
		"content: {media_dir: ../canary9}\ntheme: {name: canary9, path: /data/canary9}\n")
	want := `level=WARN msg="settings without effect ignored" count=5 ` +
		`settings="[content.media_dir theme.name theme.path cache BLOGFLOW_CACHE_ENABLED]" hint=`
	if strings.Count(got, want) != 1 {
		t.Errorf("log lacks %s:\n%s", want, got)
	}
	if strings.Contains(got, "canary9") {
		t.Errorf("a value is logged:\n%s", got)
	}
}

// A retired setting takes a value of any kind.
func TestLoad_RetiredSettingsOfAnyKind(t *testing.T) {
	for _, yaml := range []string{
		"cache: [a]\n", "cache: a\n", "cache: {}\n",
		"content: {media_dir: [a]}\n", "content: {media_dir: \"\"}\n", "theme: {path: {a: 1}}\n",
	} {
		if got := loadLogged(t, yaml); !strings.Contains(got, "count=1 ") {
			t.Errorf("%q: no line for one setting:\n%s", yaml, got)
		}
	}
}

func TestLoad_NoRetiredSettingsNoLine(t *testing.T) {
	t.Setenv("BLOGFLOW_CACHE_ENABLED", "")
	for _, yaml := range []string{"", "content: {}\ntheme: {}\n", "cache:\ntheme:\n", "site: {title: t}\n"} {
		if got := loadLogged(t, yaml); strings.Contains(got, "without effect") {
			t.Errorf("%q: %s", yaml, got)
		}
	}
}
