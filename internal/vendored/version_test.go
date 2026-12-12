package vendored

import "testing"

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"11.13.0", "11.13.0", 0},
		{"v11.13.0", "11.13.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.0.1", "1.0.0", 1},
		{"1.9.0", "1.10.0", -1},
		{"2.0.0", "1.99.99", 1},
		{"12.4.1", "11.17.2", 1},
		{"1.0.0+build.1", "1.0.0+build.2", 0},
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1},
		{"1.0.0-alpha.beta", "1.0.0-beta", -1},
		{"1.0.0-beta", "1.0.0-beta.2", -1},
		{"1.0.0-beta.2", "1.0.0-beta.11", -1},
		{"1.0.0-beta.11", "1.0.0-rc.1", -1},
	}

	for _, tc := range tests {
		got, err := CompareVersions(tc.a, tc.b)
		if err != nil {
			t.Errorf("CompareVersions(%q, %q) error = %v", tc.a, tc.b, err)
			continue
		}
		if got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}

		// Antisymmetry: comparing the other way must flip the sign.
		back, err := CompareVersions(tc.b, tc.a)
		if err != nil {
			t.Errorf("CompareVersions(%q, %q) error = %v", tc.b, tc.a, err)
			continue
		}
		if back != -tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.b, tc.a, back, -tc.want)
		}
	}
}

func TestParseVersionRejectsInvalidVersions(t *testing.T) {
	for _, tc := range []string{
		"",
		"1",
		"1.0",
		"1.0.0.0",
		"01.0.0",
		"1.0.0-",
		"1.0.0-01",
		"1.0.0-rc..1",
		"1.0.0+",
		"1.0.0-rc.1+",
		"x.y.z",
		"1.0.0-beta!",
		"-1.0.0",
	} {
		if v, err := parseVersion(tc); err == nil {
			t.Errorf("parseVersion(%q) = %v, want an error", tc, v)
		}
	}
}

func TestParseVersionRoundTrip(t *testing.T) {
	for _, tc := range []string{
		"11.13.0",
		"1.0.0-alpha.1",
		"1.0.0+build.5",
		"1.0.0-rc.1+build.5",
	} {
		v, err := parseVersion(tc)
		if err != nil {
			t.Fatalf("parseVersion(%q): %v", tc, err)
		}
		if got := v.String(); got != tc {
			t.Errorf("parseVersion(%q).String() = %q", tc, got)
		}
	}
}

func TestIsNewer(t *testing.T) {
	tests := []struct {
		latest, current string
		want            bool
	}{
		{"12.4.1", "11.13.0", true},
		{"11.17.2", "11.13.0", true},
		{"11.13.0", "11.13.0", false},
		{"11.12.9", "11.13.0", false},
		{"11.13.1", "11.13.0", true},
	}

	for _, tc := range tests {
		got, err := IsNewer(tc.latest, tc.current)
		if err != nil {
			t.Fatalf("IsNewer(%q, %q): %v", tc.latest, tc.current, err)
		}
		if got != tc.want {
			t.Errorf("IsNewer(%q, %q) = %t, want %t", tc.latest, tc.current, got, tc.want)
		}
	}

	if _, err := IsNewer("nope", "11.13.0"); err == nil {
		t.Error("IsNewer with an invalid latest version = nil error")
	}
	if _, err := IsNewer("12.0.0", "nope"); err == nil {
		t.Error("IsNewer with an invalid current version = nil error")
	}
}

func TestMajor(t *testing.T) {
	for in, want := range map[string]int{"1.2.3": 1, "11.17.2": 11, "v12.0.0-rc.1": 12} {
		got, err := Major(in)
		if err != nil {
			t.Fatalf("Major(%q): %v", in, err)
		}
		if got != want {
			t.Errorf("Major(%q) = %d, want %d", in, got, want)
		}
	}
	if _, err := Major("eleven"); err == nil {
		t.Error("Major(\"eleven\") = nil error")
	}
}
