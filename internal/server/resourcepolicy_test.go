package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

// server.cross_origin_resource_policy reaches what the /static/ route answers
// and nothing else. A Config built without Load can hold any text, and that must
// mean same-origin, never a value that browsers ignore. #425
func TestStaticResourcePolicyHeader(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ value, static string }{
		{"", "same-origin"},
		{"same-origin", "same-origin"},
		{"same-site", "same-site"},
		{"cross-origin", "cross-origin"},
		{"anything", "same-origin"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Parallel()
			cfg := defaultTestConfig()
			cfg.Server.CrossOriginResourcePolicy = tc.value
			cfg.Server.OpsPort = 9090
			cfg.Search.Enabled = true

			s := New(cfg, slog.New(slog.DiscardHandler))
			opts := testRouteOptions()
			opts.SearchHandler = stubHandler("search")
			opts.StaticFS = fstest.MapFS{
				"a.png":        &fstest.MapFile{Data: []byte("0123456789")},
				"security.txt": &fstest.MapFile{Data: []byte("Contact: mailto:a@example.com\n")},
			}
			s.RegisterRoutes(opts)

			request := func(h http.Handler, path, header, value string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if header != "" {
					req.Header.Set(header, value)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec
			}
			check := func(rec *httptest.ResponseRecorder, label string, status int, policy string) {
				t.Helper()
				if rec.Code != status {
					t.Errorf("%s: status = %d, want %d", label, rec.Code, status)
				}
				if got := rec.Header().Values("Cross-Origin-Resource-Policy"); len(got) != 1 || got[0] != policy {
					t.Errorf("%s: Cross-Origin-Resource-Policy = %q, want %q", label, got, policy)
				}
			}
			public := s.httpServer.Handler

			file := request(public, "/static/a.png", "", "")
			check(file, "a static file", http.StatusOK, tc.static)
			check(request(public, "/static/a.png", "If-None-Match", file.Header().Get("ETag")), "not modified", http.StatusNotModified, tc.static)
			check(request(public, "/static/no.png", "", ""), "a missing static file", http.StatusNotFound, tc.static)

			// Pages, the post list and the static homepage: TestCSPPerPageClass.
			check(request(public, "/feed.xml", "", ""), "the feed", http.StatusOK, "same-origin")
			check(request(public, "/search?q=x", "", ""), "search", http.StatusOK, "same-origin")
			check(request(public, "/.well-known/security.txt", "", ""), "security.txt", http.StatusOK, "same-origin")
			check(request(s.opsServer.Handler, "/healthz", "", ""), "the ops port", http.StatusOK, "same-origin")
		})
	}
}
