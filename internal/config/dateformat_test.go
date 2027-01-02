package config

import (
	"bytes"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// loadWithLogs loads the YAML and returns the config plus the whole log
// capture at debug level.
func loadWithLogs(t *testing.T, yaml string) (*Config, string) {
	t.Helper()
	var buf bytes.Buffer
	cfg, err := loadYAML(yaml, WithLogger(testLogger(&buf)))
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	return cfg, buf.String()
}

// The detection predicate of #509: a layout with no Go date-format element
// prints as it stands for every time, so it must never reach the templates.
// The KEPT rows assert the printed value, so a later change to a different
// predicate fails a test.
func TestHasDateLayout(t *testing.T) {
	kept := []struct {
		layout string
		prints string // what dateLayoutProbeUTC formats the layout to
	}{
		{"MST", "UTC"},
		{"-0700", "+0000"},
		{"3:04PM", "1:23AM"},
		{"2006", "1987"},
		{"2006年1月2日", "1987年3月4日"},
		{"January 2, 2006", "March 4, 1987"},
		{"2006-01-02", "1987-03-04"},
		{"2 January 2006", "4 March 1987"},
		// The fractional-second, second and compound-second elements: a probe
		// cleanup that zeroed the nanoseconds or moved the seconds onto the
		// reference values would misclassify these as no-layout.
		{".000", ".678"},
		{".000000", ".678901"},
		{".000000000", ".678901000"},
		{"05", "45"},
		{"5", "45"},
		{"15:04:05.000", "01:23:45.678"},
	}
	for _, tc := range kept {
		if !hasDateLayout(tc.layout) {
			t.Errorf("hasDateLayout(%q) = false, want true", tc.layout)
			continue
		}
		if got := dateLayoutProbeUTC.Format(tc.layout); got != tc.prints {
			t.Errorf("probe prints %q for layout %q, want %q", got, tc.layout, tc.prints)
		}
	}

	refused := []string{
		"YYYY-MM-DD",
		"DD/MM/YYYY",
		"%Y-%m-%d",
		"yyyy-mm-dd",
		"   ",
		"MARKER-YY/DD",
		"", // the helper answers false; the Load path still refuses "" (below)
	}
	for _, layout := range refused {
		if hasDateLayout(layout) {
			t.Errorf("hasDateLayout(%q) = true, want false", layout)
		}
	}
}

// The probes differ in every field a Go layout token can render and carry no
// Go reference values, which is what makes the equality test above decide
// "no element" and not "a literal that happens to match one time".
//
// The offset probe's zone is a fixed -7h zone on purpose: the predicate is an
// OR over the two probes, and every standard Go layout token was brute-forced
// against it without a misclassification (round-1 red-team). Do not "fix" the
// probe zone to reject -7h.
func TestDateLayoutProbesCarryNoReferenceValues(t *testing.T) {
	probes := []time.Time{dateLayoutProbeUTC, dateLayoutProbeOffset}
	names := []string{"UTC", "offset"}
	for i, probe := range probes {
		name := names[i]
		switch {
		case probe.Year() == 2006:
			t.Errorf("%s probe: year is the reference year", name)
		case probe.Month() == time.January:
			t.Errorf("%s probe: month is the reference month", name)
		case probe.Day() == 2:
			t.Errorf("%s probe: day is the reference day", name)
		case probe.Hour() == 3 || probe.Hour() == 15:
			t.Errorf("%s probe: hour is a reference hour", name)
		case probe.Minute() == 4:
			t.Errorf("%s probe: minute is the reference minute", name)
		case probe.Second() == 5:
			t.Errorf("%s probe: second is the reference second", name)
		case probe.Nanosecond() == 0:
			t.Errorf("%s probe: nanosecond is zero", name)
		case probe.Weekday() == time.Monday:
			t.Errorf("%s probe: weekday is the reference weekday", name)
		case probe.Location().String() == "MST":
			t.Errorf("%s probe: zone name is the reference zone name", name)
		}
	}
	// The two probes differ pairwise in every field a token can render, so a
	// collision on one probe alone is caught and the OR predicate cannot lean
	// on one time.
	p1, p2 := probes[0], probes[1]
	differ := []struct {
		field string
		a     any
		b     any
	}{
		{"year", p1.Year(), p2.Year()},
		{"month", p1.Month(), p2.Month()},
		{"day", p1.Day(), p2.Day()},
		{"hour", p1.Hour(), p2.Hour()},
		{"minute", p1.Minute(), p2.Minute()},
		{"second", p1.Second(), p2.Second()},
		{"nanosecond", p1.Nanosecond(), p2.Nanosecond()},
		{"weekday", p1.Weekday(), p2.Weekday()},
		{"zone", p1.Location().String(), p2.Location().String()},
	}
	for _, d := range differ {
		if d.a == d.b {
			t.Errorf("the probes share the %s (%v)", d.field, d.a)
		}
	}
}

// The pinned WARN texts (T-file v2 Group 1). Both pinning tests assert these
// constants, so the two tests cannot drift from each other or from the texts.
const (
	dateFormatWarnMsg  = "content.date_format has no date layout, so the default layout is used"
	dateFormatWarnHint = `the value is a Go time layout, for example 2006-01-02 or January 2, 2006; see "Date Format" in docs/content-authoring.md`
)

// warnLineWants returns the two log fragments a pinned WARN must contain:
// the message (no internal quote, pinned byte-for-byte) and the hint in its
// logged, quote-escaped form — the text handler logs " as \". Built from the
// constants so a shortened repeat line fails the assertion that pins the hint.
func warnLineWants() (msgWant, hintWant string) {
	return "level=WARN msg=\"" + dateFormatWarnMsg + "\"",
		"hint=\"" + strings.ReplaceAll(dateFormatWarnHint, "\"", "\\\"") + "\""
}

// A value with no date layout is replaced by the default and named in exactly
// one WARN; no byte of the value is echoed.
func TestLoad_DateFormatNoDateLayout(t *testing.T) {
	rows := []struct {
		value string
		// forbiddenFold is an optional byte, asserted case-insensitively
		// against the WHOLE capture. It must occur in no expected log word.
		// Every substring of "QqQq" contains a 'q', so a row with fold "q"
		// kills every echo of length >= 1 in any attribute, any hint/message
		// suffix, and any case-folded echo — a hand-listed word set does not.
		forbiddenFold string
	}{
		{value: "YYYY-MM-DD"},
		{value: "MARKER-YY/DD"},
		{value: "ABC\nDEF"},
		{value: "   "},
		{value: "QqQq", forbiddenFold: "q"},
	}
	msgWant, hintWant := warnLineWants()
	for _, row := range rows {
		value := row.value
		yaml := "content: {date_format: \"" + strings.ReplaceAll(value, "\n", `\n`) + "\"}\n"
		cfg, got := loadWithLogs(t, yaml)
		if cfg.Content.DateFormat != Default().Content.DateFormat {
			t.Errorf("date_format %q: stored %q, want the default %q", value, cfg.Content.DateFormat, Default().Content.DateFormat)
		}
		if strings.Count(got, dateFormatWarnMsg) != 1 {
			t.Errorf("date_format %q: WARN count %d, want 1:\n%s", value, strings.Count(got, dateFormatWarnMsg), got)
		}
		if !strings.Contains(got, msgWant) || !strings.Contains(got, hintWant) {
			t.Errorf("date_format %q: log lacks the pinned line %s %s:\n%s", value, msgWant, hintWant, got)
		}
		if strings.Contains(got, value) || (value != "   " && strings.Contains(got, strings.TrimSpace(value))) {
			t.Errorf("date_format %q: a part of the value is echoed:\n%s", value, got)
		}
		if row.forbiddenFold != "" {
			fold := strings.ToLower(row.forbiddenFold)
			// Precondition guard: the pinned texts must not carry the fold
			// letter themselves, or a future wording change would fail the
			// row for the wrong reason.
			if strings.Contains(strings.ToLower(msgWant+hintWant), fold) {
				t.Fatalf("date_format %q: the pinned line contains %q — choose a marker letter absent from the pinned line", value, row.forbiddenFold)
			}
			if strings.Contains(strings.ToLower(got), fold) {
				t.Errorf("date_format %q: the capture carries %q (case-insensitive) — a part of the value is echoed:\n%s", value, row.forbiddenFold, got)
			}
		}
	}
}

// The WARN repeats on every Load while a no-layout value stands: the CHANGELOG
// entry and the Date Format section promise "one WARN at the start and at each
// reload while such a value stands". One Loader, one mutable MapFS, four
// steps, each asserting the BUFFER DELTA (capture length before → after):
//
//  1. Load with MARKER-YY/DD → the WARN exactly once, the pinned line, the
//     default stored.
//  2. Reload, same file (the value still stands) → the WARN exactly once
//     again. Kills a warn-once-per-Loader guard.
//  3. Rewrite to 2006-01-02, Reload → the WARN ZERO times, the value kept.
//  4. Rewrite back to MARKER-YY/DD, Reload → the WARN exactly once again, the
//     default stored. Kills a guard keyed on the value rather than on the
//     Loader.
//
// The whole capture holds the message exactly 3 times. The message and hint
// are pinned on EVERY warned repeat, not only the count — a shortened second
// line fails. The invalid-config step is not repeated here;
// TestLoad_DateFormatInvalidConfigNoWarn covers it. No shared state, no
// t.Parallel.
func TestLoad_DateFormatWarnRepeatsEveryReload(t *testing.T) {
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("content:\n  date_format: \"MARKER-YY/DD\"\n")},
	}
	var buf bytes.Buffer
	loader := NewLoader(fsys, WithLogger(testLogger(&buf)))
	msgWant, hintWant := warnLineWants()

	delta := func(step string, fn func() error) string {
		before := buf.Len()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		return buf.String()[before:]
	}
	stepWarn := func(step, d string) {
		if n := strings.Count(d, dateFormatWarnMsg); n != 1 {
			t.Errorf("%s: WARN count %d, want 1:\n%s", step, n, d)
		}
		if !strings.Contains(d, msgWant) || !strings.Contains(d, hintWant) {
			t.Errorf("%s: the repeat lacks the pinned line %s %s:\n%s", step, msgWant, hintWant, d)
		}
	}

	// 1. Load: the WARN once, the default stored.
	d := delta("step 1 (Load)", func() error { _, err := loader.Load(); return err })
	stepWarn("step 1 (Load)", d)
	if loader.Get().Content.DateFormat != Default().Content.DateFormat {
		t.Errorf("step 1: stored %q, want the default", loader.Get().Content.DateFormat)
	}

	// 2. Reload with the same file: the value still stands, the WARN repeats.
	d = delta("step 2 (Reload, same file)", func() error { _, err := loader.Reload(); return err })
	stepWarn("step 2 (Reload, same file)", d)

	// 3. A valid layout: no WARN, the value kept as written.
	fsys["site.yaml"] = &fstest.MapFile{Data: []byte("content:\n  date_format: \"2006-01-02\"\n")}
	d = delta("step 3 (Reload, valid layout)", func() error { _, err := loader.Reload(); return err })
	if n := strings.Count(d, dateFormatWarnMsg); n != 0 {
		t.Errorf("step 3: WARN count %d, want 0:\n%s", n, d)
	}
	if loader.Get().Content.DateFormat != "2006-01-02" {
		t.Errorf("step 3: stored %q, want 2006-01-02", loader.Get().Content.DateFormat)
	}

	// 4. Back to the no-layout value: the WARN repeats, the default is stored.
	fsys["site.yaml"] = &fstest.MapFile{Data: []byte("content:\n  date_format: \"MARKER-YY/DD\"\n")}
	d = delta("step 4 (Reload, value stands again)", func() error { _, err := loader.Reload(); return err })
	stepWarn("step 4 (Reload, value stands again)", d)
	if loader.Get().Content.DateFormat != Default().Content.DateFormat {
		t.Errorf("step 4: stored %q, want the default", loader.Get().Content.DateFormat)
	}

	if n := strings.Count(buf.String(), dateFormatWarnMsg); n != 3 {
		t.Errorf("whole-capture WARN count %d, want 3:\n%s", n, buf.String())
	}
}

// A valid layout is kept as written and logs no WARN.
func TestLoad_DateFormatValidKept(t *testing.T) {
	for _, value := range []string{"2006-01-02", "January 2, 2006", "2 January 2006", "3:04PM", "2006年1月2日"} {
		cfg, got := loadWithLogs(t, "content: {date_format: \""+value+"\"}\n")
		if cfg.Content.DateFormat != value {
			t.Errorf("date_format %q: stored %q, want it kept", value, cfg.Content.DateFormat)
		}
		if strings.Contains(got, dateFormatWarnMsg) {
			t.Errorf("date_format %q: a WARN was logged:\n%s", value, got)
		}
	}
}

// "" is not normalized: the existing refusal stands, and the load fails.
func TestLoad_DateFormatEmptyStillRefused(t *testing.T) {
	var buf bytes.Buffer
	_, err := loadYAML("content: {date_format: \"\"}\n", WithLogger(testLogger(&buf)))
	if err == nil {
		t.Fatal("Load() with an empty date_format succeeded, want a refusal")
	}
	if !strings.Contains(err.Error(), "content.date_format") {
		t.Errorf("error does not name the setting: %v", err)
	}
	if strings.Contains(buf.String(), dateFormatWarnMsg) {
		t.Errorf("an empty value logged the no-layout WARN:\n%s", buf.String())
	}
}

// A load whose config fails validation publishes nothing and logs no
// date_format WARN: the normalization runs after Validate.
func TestLoad_DateFormatInvalidConfigNoWarn(t *testing.T) {
	var buf bytes.Buffer
	_, err := loadYAML("content: {date_format: \"YYYY-MM-DD\", posts_per_page: 0}\n", WithLogger(testLogger(&buf)))
	if err == nil {
		t.Fatal("Load() with an invalid posts_per_page succeeded, want a refusal")
	}
	if strings.Contains(buf.String(), dateFormatWarnMsg) {
		t.Errorf("a failed-Validate load logged the no-layout WARN:\n%s", buf.String())
	}
}
