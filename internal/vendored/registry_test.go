package vendored

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// fakeDoer records the request and returns a canned response.
type fakeDoer struct {
	status  int
	body    string
	err     error
	lastURL string
	lastUA  string
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	f.lastURL = req.URL.String()
	f.lastUA = req.Header.Get("User-Agent")
	if f.err != nil {
		return nil, f.err
	}
	status := f.status
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Body:       io.NopCloser(strings.NewReader(f.body)),
		Header:     make(http.Header),
	}, nil
}

func TestFetchLatestVersion(t *testing.T) {
	doer := &fakeDoer{body: `{"name":"mermaid","version":"12.4.1"}`}

	got, err := FetchLatestVersion(context.Background(), doer, "https://registry.npmjs.org", "mermaid")
	if err != nil {
		t.Fatalf("FetchLatestVersion: %v", err)
	}
	if got != "12.4.1" {
		t.Errorf("FetchLatestVersion = %q, want %q", got, "12.4.1")
	}
	if want := "https://registry.npmjs.org/mermaid/latest"; doer.lastURL != want {
		t.Errorf("requested %q, want %q", doer.lastURL, want)
	}
	if doer.lastUA == "" {
		t.Error("request had no User-Agent")
	}
}

func TestFetchLatestVersionTrailingSlashAndScope(t *testing.T) {
	doer := &fakeDoer{body: `{"version":"1.0.0"}`}

	if _, err := FetchLatestVersion(context.Background(), doer, "https://registry.example.com/", "@mermaid-js/parser"); err != nil {
		t.Fatalf("FetchLatestVersion: %v", err)
	}
	if want := "https://registry.example.com/@mermaid-js/parser/latest"; doer.lastURL != want {
		t.Errorf("requested %q, want %q", doer.lastURL, want)
	}
}

func TestFetchLatestVersionErrors(t *testing.T) {
	tests := []struct {
		name    string
		doer    *fakeDoer
		wantSub string
	}{
		{
			name:    "transport error",
			doer:    &fakeDoer{err: errors.New("dial tcp: connection refused")},
			wantSub: "connection refused",
		},
		{
			name:    "not found",
			doer:    &fakeDoer{status: http.StatusNotFound, body: `{"error":"Not found"}`},
			wantSub: "unexpected status",
		},
		{
			name:    "malformed json",
			doer:    &fakeDoer{body: `{"version":`},
			wantSub: "decode",
		},
		{
			name:    "missing version",
			doer:    &fakeDoer{body: `{}`},
			wantSub: "invalid version",
		},
		{
			name:    "invalid version",
			doer:    &fakeDoer{body: `{"version":"latest-and-greatest"}`},
			wantSub: "invalid version",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := FetchLatestVersion(context.Background(), tc.doer, RegistryDefault, "mermaid")
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("FetchLatestVersion = %q, %v; want error containing %q", got, err, tc.wantSub)
			}
		})
	}
}

func TestFetchLatestVersionRejectsNilClient(t *testing.T) {
	if _, err := FetchLatestVersion(context.Background(), nil, RegistryDefault, "mermaid"); err == nil {
		t.Fatal("FetchLatestVersion with a nil client = nil error")
	}
}
