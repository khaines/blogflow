package vendored

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// version is a parsed semantic version (https://semver.org): major.minor.patch
// with optional prerelease identifiers and build metadata. Build metadata is
// kept for round-tripping but never affects ordering.
type version struct {
	major      int
	minor      int
	patch      int
	prerelease []string
	build      string
}

// parseVersion parses a semantic version. A leading "v" is tolerated because
// release notes and tags are often written that way; everything else follows
// semver strictly.
func parseVersion(s string) (version, error) {
	orig := s
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if s == "" {
		return version{}, errors.New("empty version")
	}

	var build string
	if core, meta, found := strings.Cut(s, "+"); found {
		s = core
		build = meta
		if build == "" {
			return version{}, fmt.Errorf("invalid semantic version %q: empty build metadata", orig)
		}
		for _, id := range strings.Split(build, ".") {
			if err := validateIdentifier(id, false); err != nil {
				return version{}, fmt.Errorf("invalid semantic version %q: build metadata: %w", orig, err)
			}
		}
	}

	var prerelease []string
	if core, pre, found := strings.Cut(s, "-"); found {
		s = core
		prerelease = strings.Split(pre, ".")
		for _, id := range prerelease {
			if err := validateIdentifier(id, true); err != nil {
				return version{}, fmt.Errorf("invalid semantic version %q: prerelease: %w", orig, err)
			}
		}
	}

	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return version{}, fmt.Errorf("invalid semantic version %q: want major.minor.patch", orig)
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := parseNumber(p)
		if err != nil {
			return version{}, fmt.Errorf("invalid semantic version %q: %w", orig, err)
		}
		nums[i] = n
	}

	return version{major: nums[0], minor: nums[1], patch: nums[2], prerelease: prerelease, build: build}, nil
}

// parseNumber parses one numeric version component, rejecting empty values,
// signs, leading zeros and out-of-range numbers.
func parseNumber(p string) (int, error) {
	if p == "" {
		return 0, errors.New("empty numeric component")
	}
	if len(p) > 1 && p[0] == '0' {
		return 0, fmt.Errorf("numeric component %q has a leading zero", p)
	}
	for _, r := range p {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("numeric component %q is not a number", p)
		}
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		return 0, fmt.Errorf("numeric component %q: %w", p, err)
	}
	return n, nil
}

// validateIdentifier checks one dot-separated prerelease or build identifier.
func validateIdentifier(id string, prerelease bool) error {
	if id == "" {
		return errors.New("empty identifier")
	}
	numeric := true
	for _, r := range id {
		switch {
		case r >= '0' && r <= '9':
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-':
			numeric = false
		default:
			return fmt.Errorf("identifier %q contains invalid character %q", id, r)
		}
	}
	if prerelease && numeric && len(id) > 1 && id[0] == '0' {
		return fmt.Errorf("numeric identifier %q has a leading zero", id)
	}
	return nil
}

// String renders the version in canonical semver form.
func (v version) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d.%d.%d", v.major, v.minor, v.patch)
	if len(v.prerelease) > 0 {
		sb.WriteByte('-')
		sb.WriteString(strings.Join(v.prerelease, "."))
	}
	if v.build != "" {
		sb.WriteByte('+')
		sb.WriteString(v.build)
	}
	return sb.String()
}

// compare orders v against o per semver precedence: -1, 0 or 1.
func (v version) compare(o version) int {
	if c := cmp.Compare(v.major, o.major); c != 0 {
		return c
	}
	if c := cmp.Compare(v.minor, o.minor); c != 0 {
		return c
	}
	if c := cmp.Compare(v.patch, o.patch); c != 0 {
		return c
	}
	return comparePrerelease(v.prerelease, o.prerelease)
}

// comparePrerelease implements semver precedence rule 11: a version without a
// prerelease outranks one with a prerelease, numeric identifiers rank below
// alphanumeric ones, and a longer identifier list wins when all shared
// identifiers are equal.
func comparePrerelease(a, b []string) int {
	switch {
	case len(a) == 0 && len(b) == 0:
		return 0
	case len(a) == 0:
		return 1
	case len(b) == 0:
		return -1
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := compareIdentifier(a[i], b[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a), len(b))
}

// compareIdentifier orders a single prerelease identifier.
func compareIdentifier(a, b string) int {
	an, aErr := strconv.Atoi(a)
	bn, bErr := strconv.Atoi(b)
	switch {
	case aErr == nil && bErr == nil:
		return cmp.Compare(an, bn)
	case aErr == nil:
		return -1
	case bErr == nil:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

// CompareVersions compares two semantic versions, returning -1 when a sorts
// before b, 0 when they are equal, and 1 when a sorts after b. Build metadata is
// ignored, as required by semver.
func CompareVersions(a, b string) (int, error) {
	va, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	vb, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	return va.compare(vb), nil
}

// IsNewer reports whether latest is a higher version than current.
func IsNewer(latest, current string) (bool, error) {
	c, err := CompareVersions(latest, current)
	if err != nil {
		return false, err
	}
	return c > 0, nil
}

// Major returns the major version component of v, so callers can distinguish a
// routine patch/minor drift from a major upgrade that needs a planned
// migration.
func Major(v string) (int, error) {
	pv, err := parseVersion(v)
	if err != nil {
		return 0, err
	}
	return pv.major, nil
}
