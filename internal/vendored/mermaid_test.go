package vendored

import (
	"strings"
	"testing"
)

func TestExtractMermaidVersion(t *testing.T) {
	tests := []struct {
		name    string
		bundle  string
		want    string
		wantSub string
	}{
		{
			name:   "minified info module",
			bundle: `var a,b;Eot={version:"11.13.0"},Sot=o(()=>Eot.version,"getVersion");`,
			want:   "11.13.0",
		},
		{
			name:   "repeated identical literals",
			bundle: `{version:"11.13.0"}{version:"11.13.0"}`,
			want:   "11.13.0",
		},
		{
			name:   "prerelease version",
			bundle: `{version:"13.0.0-alpha.4"}`,
			want:   "13.0.0-alpha.4",
		},
		{
			name:    "no version literal",
			bundle:  `var a = 1;`,
			wantSub: "no version literal",
		},
		{
			name:    "conflicting literals",
			bundle:  `{version:"11.13.0"}{version:"11.17.2"}`,
			wantSub: "conflicting version literals",
		},
		{
			name:    "invalid version literal",
			bundle:  `{version:"eleven"}`,
			wantSub: "Mermaid bundle version",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExtractMermaidVersion([]byte(tc.bundle))
			if tc.wantSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("ExtractMermaidVersion(%q) = %q, %v; want error containing %q", tc.bundle, got, err, tc.wantSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("ExtractMermaidVersion(%q): %v", tc.bundle, err)
			}
			if got != tc.want {
				t.Errorf("ExtractMermaidVersion(%q) = %q, want %q", tc.bundle, got, tc.want)
			}
		})
	}
}
