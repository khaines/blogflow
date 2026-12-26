package main

import (
	"context"
	"html/template"
	"io/fs"
	"log/slog"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/search"
	"github.com/khaines/blogflow/internal/server/handlers"
)

// discardLogger returns a logger that discards all output, for quiet tests.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(discard{}, nil))
}

// TestContentReloader_ScanFailureRetainsSnapshot verifies that when a content
// rescan fails, the previously published snapshot remains active and the
// generation counter does not advance (design §3.2 #14 / §3.3), and that the
// next good reload takes a removed post offline.
func TestContentReloader_ScanFailureRetainsSnapshot(t *testing.T) {
	post := func(slug string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte("---\ntitle: T\nslug: " + slug + "\ndate: 2026-01-01\n---\nBody")}
	}
	tests := map[string]func(files *unreadableDirFS){
		"duplicate slug":        func(f *unreadableDirFS) { f.MapFS["posts/sub/copy.md"] = post("kept") },
		"vanished subdirectory": func(f *unreadableDirFS) { f.gone = "posts/sub" },
	}
	for name, breakContent := range tests {
		t.Run(name, func(t *testing.T) {
			files := &unreadableDirFS{MapFS: fstest.MapFS{
				"posts/removed.md":  post("removed"),
				"posts/sub/kept.md": post("kept"),
			}}
			scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
			deps := handlers.NewDeps(config.Default(), &content.Index{}, nil)
			reloader := newContentReloader(scanner, files, deps, nil, nil, nil, discardLogger())
			if err := reloader(); err != nil {
				t.Fatalf("first reload: %v", err)
			}
			before := deps.LoadSnapshot()

			delete(files.MapFS, "posts/removed.md")
			breakContent(files)
			if err := reloader(); err == nil {
				t.Fatal("expected reloader to return an error when content scan fails")
			}
			if snap := deps.LoadSnapshot(); snap != before || snap.Generation != before.Generation {
				t.Error("snapshot changed after a failed scan; the previous snapshot should be retained")
			}
			if got := deps.PostCount(); got != 2 {
				t.Errorf("post count after the failed scan = %d, want 2", got)
			}

			delete(files.MapFS, "posts/sub/copy.md")
			files.gone = ""
			if err := reloader(); err != nil {
				t.Fatalf("next reload: %v", err)
			}
			if _, ok := deps.LoadIndex().BySlug["removed"]; ok || deps.PostCount() != 1 {
				t.Errorf("the removed post is still published; post count = %d", deps.PostCount())
			}
		})
	}
}

// unreadableDirFS lists the directory named gone in its parent and then does not
// find it, as when it disappears during a walk.
type unreadableDirFS struct {
	fstest.MapFS
	gone string
}

func (f *unreadableDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == f.gone {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	return f.MapFS.ReadDir(name)
}

func searchTestIndex() *content.Index {
	idx := &content.Index{BySlug: make(map[string]*content.Post)}
	p := &content.Post{Slug: "hello", Content: template.HTML("<p>overlay filesystem</p>")} //nolint:gosec // test data
	p.Title = "Hello overlay"
	p.Date = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	idx.Posts = []*content.Post{p}
	idx.BySlug[p.Slug] = p
	return idx
}

// TestPublishContentSnapshot_BuildsSearchWhenEnabled verifies the wiring helper
// builds and publishes a queryable search index when buildSearch is true.
func TestPublishContentSnapshot_BuildsSearchWhenEnabled(t *testing.T) {
	deps := handlers.NewDeps(config.Default(), &content.Index{}, nil)
	idx := searchTestIndex()
	sc := config.Default().Search
	sc.Enabled = true

	publishContentSnapshot(context.Background(), deps, idx, true, sc, slog.New(slog.NewTextHandler(discard{}, nil)))

	snap := deps.LoadSnapshot()
	if snap.Search == nil {
		t.Fatal("expected non-nil search index when buildSearch is true")
	}
	resp, err := snap.Search.Search(context.Background(), snap.Content, "overlay", search.SearchOptions{Limit: 20})
	if err != nil {
		t.Fatalf("search error: %v", err)
	}
	if resp.Total != 1 {
		t.Errorf("expected 1 result, got %d", resp.Total)
	}
}

// TestPublishContentSnapshot_NilSearchWhenDisabled verifies content is published
// with a nil search index when search is not built (router-build disabled).
func TestPublishContentSnapshot_NilSearchWhenDisabled(t *testing.T) {
	deps := handlers.NewDeps(config.Default(), &content.Index{}, nil)
	idx := searchTestIndex()

	publishContentSnapshot(context.Background(), deps, idx, false, config.SearchConfig{}, slog.New(slog.NewTextHandler(discard{}, nil)))

	snap := deps.LoadSnapshot()
	if snap.Search != nil {
		t.Fatal("expected nil search index when buildSearch is false")
	}
	if snap.Content != idx {
		t.Error("content should still be published")
	}
	if deps.PostCount() != 1 {
		t.Errorf("PostCount = %d, want 1", deps.PostCount())
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
