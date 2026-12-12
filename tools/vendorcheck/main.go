// Command vendorcheck verifies a vendored third-party bundle against its
// manifest and reports whether upstream has published a newer release.
//
// It is a CI and maintenance helper: it is not compiled into the blogflow
// binary and is run from the Vendored Mermaid workflow (see
// .github/workflows/mermaid-vendor-check.yml) or by hand before bumping a
// bundle.
//
// Blocking policy:
//   - A checksum/size mismatch against the manifest is a hard failure (exit 1).
//     It means the vendored bytes and the manifest disagree, which is exactly
//     the tampering or half-finished-upgrade case the manifest exists to catch.
//     The same check also runs on every pull request as `go test ./...`, so this
//     is a second chance to see it, not the only one.
//   - A stale vendored copy (upstream has published something newer) is reported
//     with a GitHub Actions warning annotation and exits 0 unless -strict is
//     set. Failing on drift would turn every unrelated pull request red the day
//     upstream ships a release, and an upgrade needs a deliberate review of
//     Mermaid's rendering and securityLevel behaviour.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"time"

	"github.com/khaines/blogflow/internal/vendored"
)

// options holds the command-line configuration.
type options struct {
	manifest    string
	repo        string
	registry    string
	latest      string
	strict      bool
	annotations bool
	timeout     time.Duration
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "vendorcheck: %v\n", err)
		os.Exit(1)
	}
}

// run is main's body, split out so every error path returns instead of calling
// os.Exit, deferred cleanups can run, and tests can capture the report.
func run(args []string, stdout io.Writer) error {
	opts, err := parseFlags(args)
	if err != nil {
		return err
	}

	// 1. Integrity: the vendored bytes must match the manifest exactly.
	manifestPath := path.Clean(opts.manifest)
	if err := vendored.ValidateRelativePath(manifestPath); err != nil {
		return fmt.Errorf("-manifest: %w", err)
	}

	repoFS := os.DirFS(opts.repo)
	data, err := fs.ReadFile(repoFS, manifestPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	manifest, err := vendored.ParseManifest(data)
	if err != nil {
		return err
	}
	if err := manifest.Verify(repoFS, path.Dir(manifestPath)); err != nil {
		annotate(opts, stdout, "error", "%v", err)
		return err
	}
	writef(stdout, "%s: %d/%d file(s) match %s\n", manifestPath, len(manifest.Files), len(manifest.Files), manifest.Name)

	// 2. Drift: report when upstream has moved on. Never fatal unless -strict.
	latest := opts.latest
	if latest == "" {
		latest, err = fetchLatest(opts, manifest.PackageName)
		if err != nil {
			// A registry outage must not fail the job; it is noise, not drift.
			annotate(opts, stdout, "warning", "could not check upstream version: %v", err)
			return nil
		}
	}

	newer, err := vendored.IsNewer(latest, manifest.Version)
	if err != nil {
		return fmt.Errorf("%s version (%s) or upstream version (%s): %w", manifest.Name, manifest.Version, latest, err)
	}
	if !newer {
		writef(stdout, "%s %s is up to date (registry %s reports %s)\n", manifest.Name, manifest.Version, opts.registry, latest)
		return nil
	}

	msg := fmt.Sprintf("vendored %s is %s; upstream latest is %s — update procedure: %s", manifest.Name, manifest.Version, latest, manifest.UpdateProcedure)
	crossesMajor, err := majorGap(manifest.Version, latest)
	if err != nil {
		return err
	}
	if crossesMajor {
		msg += " (major version gap: evaluate the changelog and securityLevel behaviour before upgrading)"
	} else {
		msg += " (same major version: a routine bump)"
	}

	if opts.strict {
		// The non-zero exit is the signal; only emit an annotation when the
		// caller asked for GitHub-formatted output, so the message is not
		// printed twice.
		if opts.annotations {
			annotate(opts, stdout, "error", "%s", msg)
		}
		return errors.New(msg)
	}
	annotate(opts, stdout, "warning", "%s", msg)
	return nil
}

// parseFlags parses args into options and validates the numeric/bounded values.
func parseFlags(args []string) (options, error) {
	var opts options
	set := flag.NewFlagSet("vendorcheck", flag.ContinueOnError)
	set.StringVar(&opts.manifest, "manifest", "defaults/static/js/mermaid.manifest.json", "manifest path, relative to -repo")
	set.StringVar(&opts.repo, "repo", ".", "repository root to read the manifest and vendored files from")
	set.StringVar(&opts.registry, "registry", vendored.RegistryDefault, "npm-compatible registry base URL")
	set.StringVar(&opts.latest, "latest", "", "skip the registry lookup and use this upstream version")
	set.BoolVar(&opts.strict, "strict", false, "exit non-zero when the vendored copy is behind upstream")
	set.BoolVar(&opts.annotations, "annotations", false, "emit GitHub Actions ::warning::/::error:: annotations instead of plain text")
	set.DurationVar(&opts.timeout, "timeout", 30*time.Second, "registry request timeout")
	if err := set.Parse(args); err != nil {
		return options{}, err
	}
	if opts.timeout <= 0 {
		return options{}, errors.New("-timeout must be positive")
	}
	if opts.repo == "" {
		return options{}, errors.New("-repo must not be empty")
	}
	return opts, nil
}

// fetchLatest queries the registry under a bounded context.
func fetchLatest(opts options, pkg string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opts.timeout)
	defer cancel()

	client := &http.Client{Timeout: opts.timeout}
	return vendored.FetchLatestVersion(ctx, client, opts.registry, pkg)
}

// majorGap reports whether current and latest sit in different major versions.
func majorGap(current, latest string) (bool, error) {
	cur, err := vendored.Major(current)
	if err != nil {
		return false, err
	}
	next, err := vendored.Major(latest)
	if err != nil {
		return false, err
	}
	return cur != next, nil
}

// writef writes one formatted line to the report stream. A failed write to
// stdout is not actionable — the process is about to exit — so it is ignored
// explicitly rather than surfacing as an errcheck finding.
func writef(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// annotate writes a GitHub Actions annotation (visible in the run summary and
// the pull request) when -annotations is set, and plain text otherwise.
func annotate(opts options, stdout io.Writer, level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if opts.annotations {
		writef(stdout, "::%s::%s\n", level, msg)
		return
	}
	writef(stdout, "%s: %s\n", level, msg)
}
