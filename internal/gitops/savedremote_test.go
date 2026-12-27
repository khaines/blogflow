package gitops

import (
	"fmt"
	"testing"
)

// TestPlanSavedRemote is the decision table for the URL a checkout was cloned
// from. It compares the whole plan, so a change to any field in any row fails.
// "new" means newOrigin is set; every row fetches the configured URL unless
// fetchURL is stated.
func TestPlanSavedRemote(t *testing.T) {
	tests := []struct {
		row        int
		saved      string
		configured string
		hasAuth    bool
		want       savedRemotePlan
	}{
		{
			row: 1, saved: "", configured: "https://h/r",
			want: savedRemotePlan{fetchURL: "https://h/r"},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 2, saved: "https://u:p@h/r", configured: "https://h/r",
			want: savedRemotePlan{fetchURL: "", warnStored: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 3, saved: "https://u:p@h/r", configured: "https://h/r", hasAuth: true,
			want: savedRemotePlan{fetchURL: "https://h/r", scrub: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 4, saved: "https://u:p@h/old", configured: "https://h/new",
			want: savedRemotePlan{fetchURL: "https://h/new", warnStored: true, warnMoved: true, adviseToken: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 5, saved: "https://u:p@h/old", configured: "https://h/new", hasAuth: true,
			want: savedRemotePlan{fetchURL: "https://h/new", scrub: true, warnMoved: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 6, saved: "http://u:p@h/r", configured: "https://h/r",
			want: savedRemotePlan{
				fetchURL: "https://h/r", newOrigin: "https://h/r", scrub: true,
				warnMoved: true, adviseToken: true, adviseReplace: true,
			},
		},
		{
			row: 7, saved: "http://h/r", configured: "https://h/r", hasAuth: true,
			want: savedRemotePlan{fetchURL: "https://h/r", newOrigin: "https://h/r", scrub: true, warnMoved: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 8, saved: "git://u:p@h/r", configured: "https://h/r",
			want: savedRemotePlan{fetchURL: "https://h/r", newOrigin: "https://h/r", warnMoved: true, adviseToken: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 9, saved: "http://u:p@h/r", configured: "http://h/r",
			want: savedRemotePlan{fetchURL: "http://h/r", scrub: true, warnIgnored: true, adviseReplace: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 10, saved: "http://u:p@old/r", configured: "http://new/r",
			want: savedRemotePlan{fetchURL: "http://new/r", scrub: true, warnIgnored: true, warnMoved: true, adviseReplace: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			row: 11, saved: "https://u:p@h/r", configured: "http://h/r",
			want: savedRemotePlan{fetchURL: "http://h/r", warnIgnored: true, warnMoved: true},
		},
		{
			// An unreadable or unsupported saved URL carries no credential, so it
			// is reported as moved and never rewritten: nothing there could have
			// sent the token.
			row: 12, saved: "ftp://h/r", configured: "https://h/r",
			want: savedRemotePlan{fetchURL: "https://h/r", warnMoved: true},
		},
		{
			row: 13, saved: "ssh://git@h/r", configured: "http://h/r",
			want: savedRemotePlan{fetchURL: "http://h/r", warnMoved: true},
		},
		{
			// A local configured path is not encrypted, so no text may call the new
			// origin encrypted -- but it is not a plaintext transport either, so the
			// rewrite still happens.
			row: 14, saved: "http://h/r", configured: "/srv/content",
			want: savedRemotePlan{fetchURL: "/srv/content", newOrigin: "/srv/content", warnMoved: true},
		},
		{ //nolint:gosec // G101: fixture URL, not a real credential.
			// The operator removed a bare "?": the same repository, so its only
			// credential is still used.
			row: 15, saved: "https://u:p@h/r.git?", configured: "https://h/r.git",
			want: savedRemotePlan{fetchURL: "", warnStored: true},
		},
		{
			row: 16, saved: "http://h/r.git?", configured: "https://h/r.git",
			want: savedRemotePlan{fetchURL: "https://h/r.git", newOrigin: "https://h/r.git", warnMoved: true},
		},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("row%d", tt.row), func(t *testing.T) {
			got := planSavedRemote(tt.saved, tt.configured, tt.hasAuth)
			if got != tt.want {
				t.Fatalf("planSavedRemote(%q, %q, hasAuth=%v)\n got %+v\nwant %+v",
					tt.saved, tt.configured, tt.hasAuth, got, tt.want)
			}
		})
	}
}

// TestSavedRemoteHelpers pins the two small helpers the plan is built on: the
// protocol comes from go-git's endpoint parser, and an ssh login is not a
// credential.
func TestSavedRemoteHelpers(t *testing.T) {
	protocolTests := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"https://h/r", "https"},
		{"http://h/r", "http"},
		{"git://h/r", "git"},
		{"ssh://git@h/r", ""},
		{"git@h:r", ""},
		{"/srv/content", ""},
		{"ftp://h/r", ""},
		{"http://", ""},
	}
	for _, tt := range protocolTests {
		if got := savedRemoteProtocol(tt.raw); got != tt.want {
			t.Errorf("savedRemoteProtocol(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}

	credentialTests := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"https://h/r", ""},
		{"https://u:p@h/r", "https"},
		{"http://u:p@h/r", "http"},
		{"http://u@h/r", "http"},
		{"http://@h/r", ""},
		{"git://u:p@h/r", "git"},
		{"ssh://git@h/r", ""},
		{"git@h:r", ""},
	}
	for _, tt := range credentialTests {
		if got := savedCredentialScheme(tt.raw); got != tt.want {
			t.Errorf("savedCredentialScheme(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}
