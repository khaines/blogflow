// Package gitops provides content synchronization and git operations for BlogFlow.
package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/filesystem/dotgit"
	"github.com/khaines/blogflow/internal/config"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ErrRepoURLRefused is returned by CloneOrPull when it refuses the repository
// URL. Nothing was sent and no file was changed. The same URL is always refused.
// The text holds no part of the URL.
var ErrRepoURLRefused = errors.New("gitops: the content repository URL is refused")

// Puller handles git clone and pull operations for content/theme repos.
type Puller struct {
	auth transport.AuthMethod
	// sshKeys is the parsed deploy key when an SSH key is configured (the same
	// object auth holds). It exists separately because the login name is not
	// fixed: resolveRemote copies it per repository URL and sets the URL's user
	// name (#520). Guarded by mu, like the rest of CloneOrPull's state.
	sshKeys    *ssh.PublicKeys
	logger     *slog.Logger
	SparseDirs []string // if non-empty, only these directories are checked out
	depth      int      // git clone/fetch depth; 1 = shallowest

	// mu serialises CloneOrPull. One sync at a time is a correctness
	// requirement, not just tidiness: reclaimScaffolding deletes staging and
	// holding directories it does not own, and SparseDirs is normalised in
	// place. Deployments must therefore run exactly one pulling writer per
	// content volume; see docs/deployment-guide.md.
	mu sync.Mutex

	// synced is what the last reset or clone made. A sync empties it and puts it
	// back if the fetch failed or left the commit as it was; a failed update or cleanup, a
	// panic or a new process leaves it empty, which means "reset". Guarded by mu.
	synced syncedState

	branchSaveWarn   sync.Once // warn once when the branch cannot be saved
	indexRebuildWarn sync.Once // warn once about an unreadable index

	// remoteOverrideWarned deduplicates the "sync.repo changed" warning per URL
	// pair. Guarded by mu.
	remoteOverrideWarned map[string]bool

	embeddedCredsWarn    sync.Once // warn once about ignored URL credentials
	savedRemoteWriteWarn sync.Once // warn once when .git/config cannot be updated
	persistedCredsWarn   sync.Once // warn once about credentials kept in .git/config
	// persistedPlaintextWarn warns once that credentials saved in .git/config for
	// an unencrypted repository are ignored. It has its own text: the
	// persistedCredsWarn wording recommends setting a token or embedding the
	// credentials, and both are refused on a plaintext transport.
	persistedPlaintextWarn sync.Once
	recloneNoSpaceWarn     sync.Once // warn once when a re-clone runs out of space
	// foreignScaffoldingWarn warns once that the content repo commits reserved
	// paths, which the engine never serves and never removes.
	foreignScaffoldingWarn sync.Once

	// Download back-off: consecutive failed download attempts (a first clone or
	// a re-clone) are spaced out, from downloadBackoffBase doubling to
	// downloadBackoffCap. Guarded by mu, with everything else CloneOrPull
	// holds. A Puller constructed directly (as a test does) has a nil now and
	// falls back to time.Now through p.clock().
	now         func() time.Time
	dlFails     int
	dlNotBefore time.Time
	dlRepoURL   string
	dlBranch    string
	dlDest      string
	dlReason    string // redacted text of the last failed attempt
}

// PullerOption configures optional Puller behaviour.
type PullerOption func(*Puller)

// WithCloneDepth sets the shallow clone/fetch depth.
// Values < 1 are silently clamped to 1.
func WithCloneDepth(depth int) PullerOption {
	return func(p *Puller) {
		if depth < 1 {
			depth = 1
		}
		p.depth = depth
	}
}

// NewPuller creates a git puller with the given auth configuration.
func NewPuller(authCfg *AuthConfig, logger *slog.Logger, opts ...PullerOption) (*Puller, error) {
	if authCfg == nil {
		authCfg = &AuthConfig{Method: AuthNone}
	}

	if logger == nil {
		logger = slog.Default()
	}

	var auth transport.AuthMethod
	var sshKeys *ssh.PublicKeys
	switch authCfg.Method {
	case AuthSSH:
		keys, err := ssh.NewPublicKeysFromFile("git", authCfg.SSHKeyPath, "")
		if err != nil {
			return nil, fmt.Errorf("gitops: loading SSH key: %w", err)
		}
		// The "git" user here is only the parse-time placeholder: resolveRemote
		// copies the key per call and sets the repository URL's user name.
		sshKeys = keys
		auth = keys
	case AuthToken:
		auth = &http.BasicAuth{
			Username: "x-access-token", // GitHub token auth convention
			Password: authCfg.Token,
		}
	case AuthNone:
		auth = nil // public repos
	}

	p := &Puller{auth: auth, sshKeys: sshKeys, logger: logger, depth: 1, now: time.Now}
	for _, opt := range opts {
		opt(p)
	}
	return p, nil
}

// CloneOrPull clones a repo to destPath if it doesn't exist, or pulls if it does.
// It returns true whenever it cloned or reset. At the first successful pull of a
// Puller, at the first one after it failed to update or clean it, and at each new
// commit that it fetches, it makes the checkout match the fetched commit of
// branch, limited to SparseDirs. Other pulls do not check the files. The
// contract of the results is on PullExecutor.
//
// The configured repoURL is always the source of the content: when it differs
// from the URL persisted in .git/config (a repository that was moved, renamed or
// re-pointed), the fetch is issued against repoURL, so a corrected sync.repo is
// adopted on the next sync without deleting the checkout. Credentials saved in
// .git/config are never redisplayed or forwarded to a different URL; configure
// BLOGFLOW_GIT_TOKEN or an SSH key for the new remote.
//
// A failed pull does not cost the caller its checkout. Every failure is
// classified once, here: only local repository state that a fresh clone repairs
// (see pullFailureNeedsReclone) triggers a re-clone, and that re-clone installs
// the new checkout over the old one without ever removing destPath. Transport,
// authentication and remote-side failures leave the files untouched. A reset
// that fails halfway can leave a mix of two commits on disk; the next successful
// call resets again.
//
// A download that fails repeatedly — a first clone or a re-clone — is retried
// with exponential back-off (60 s, doubling to a one-hour cap). Inside the
// window a call for the same repository, branch and destination returns an
// error naming the next attempt: a deferred download skips the clone or the
// re-clone. On the re-clone path the pull attempt still runs first — it may
// rewrite the saved remote in `.git/config` and may attempt a fetch — and the
// interrupted-re-clone sweep and partial-pack cleanup still run. Any successful
// call, a restart, or a changed repository URL, branch or destination clears
// the back-off.
//
// CloneOrPull is serialised per Puller: callers must not sync the same content
// volume concurrently, and every sync path (bootstrap, poll, webhook) must go
// through this method so the interrupted-re-clone sweep sees one writer.
//
// CloneOrPull returns ErrRepoURLRefused, before it changes a file or opens a
// connection, if repoURL is empty or config.CheckRepoURLCredentials refuses it.
// This covers the clone, the fetch and the re-clone, so a caller needs no check
// of its own. The only other URL that go-git can get is the saved origin, and
// only if it is https:// and names the same repository (planSavedRemote). A
// plaintext URL without a credential is not refused here: config.ValidateRepoURL
// decides about that.
// A ctx without a deadline gets syncPullTimeout, so no caller can forget the limit.
func (p *Puller) CloneOrPull(ctx context.Context, repoURL, branch, destPath string) (changed bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, syncPullTimeout)
		defer cancel()
	}

	tracer := otel.Tracer("github.com/khaines/blogflow/gitops")
	ctx, span := tracer.Start(ctx, "gitops.CloneOrPull")
	defer span.End()

	span.SetAttributes(attribute.String("gitops.branch", branch))

	if urlErr := p.refuseRepoURL(repoURL); urlErr != nil {
		span.SetStatus(codes.Error, urlErr.Error())
		span.RecordError(urlErr)
		return false, urlErr
	}
	// Only now: SanitizeURL guarantees nothing for a refused value.
	span.SetAttributes(attribute.String("gitops.repo_url", SanitizeURL(repoURL)))

	if len(p.SparseDirs) > 0 {
		cleaned, valErr := validateSparseDirs(p.SparseDirs)
		if valErr != nil {
			span.SetStatus(codes.Error, valErr.Error())
			span.RecordError(valErr)
			return false, fmt.Errorf("gitops: %w", valErr)
		}
		p.SparseDirs = cleaned
	}

	// An unchecked "*" would make the refspec fetch every branch, drafts included.
	if refErr := plumbing.NewBranchReferenceName(branch).Validate(); refErr != nil {
		err := fmt.Errorf("gitops: %q is not a branch name (check sync.branch): %w", branch, refErr)
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
		return false, err
	}

	last := p.synced
	p.synced = syncedState{}

	// Reclaim scaffolding left by an interrupted re-clone before deciding
	// clone-vs-pull: a swap installs the new .git last, so the decision to pull
	// depends on a checkout that may currently be parked in a holding dir.
	toleratedOrphanRecord, reclaimErr := p.reclaimScaffolding(destPath)
	if reclaimErr != nil {
		reclaimErr = redactError(reclaimErr)
		span.SetStatus(codes.Error, reclaimErr.Error())
		span.RecordError(reclaimErr)
		return false, reclaimErr
	}
	if toleratedOrphanRecord {
		// A swap record named a holding dir that is gone: dropped loudly, no live
		// name deleted, and the pull below brings the tracked tree back.
		span.SetAttributes(attribute.Bool("gitops.tolerated_orphan_record", true))
	}
	// Before the decision below: a re-clone needs the space too.
	p.removePartialPacks(destPath)

	if _, err := os.Stat(filepath.Join(destPath, ".git")); err == nil {
		span.SetAttributes(attribute.String("gitops.operation", "pull"))
		changed, pullErr := p.pull(ctx, repoURL, branch, destPath, last)
		if pullErr == nil {
			// A healthy sync proves the download path is not the problem: a stale
			// count would otherwise accelerate the next, unrelated deferral.
			p.clearDownloadBackoffLocked()
			return changed, nil
		}
		// pullErr is already redacted and bounded: pull()'s deferred redactError is
		// the single redaction point for everything a pull returns, including the
		// fetch error this branch wraps into the keep-checkout error and records
		// on the span.

		// The single repair decision point: every pull failure is classified
		// here, not inside pull(), because local repository state can fail at
		// open, HEAD, fetch and ref resolution alike.
		if !pullFailureNeedsReclone(pullErr) {
			// Every unrepairable failure reports the same thing to the caller:
			// the checkout was kept and is still being served.
			// A failed fetch wrote no file: what was trusted still is.
			if !errors.Is(pullErr, errAfterFetch) {
				p.synced = last
			}
			// The re-bound: redactError again, because the wrapper adds the
			// destination around the already-bounded inner text — the inner
			// message can be under the cut while the composed line exceeds the
			// limit — and the span records this error's text, not the inner one's.
			keepErr := redactError(newKeepCheckoutError(destPath, pullErr))
			span.SetAttributes(attribute.Bool("gitops.checkout_kept", true))
			span.SetStatus(codes.Error, keepErr.Error())
			span.RecordError(keepErr)
			return false, keepErr
		}

		// A re-clone that has already failed repeatedly is deferred inside the
		// back-off window. The sweep and the partial-pack cleanup above ran: a
		// deferral never skips housekeeping.
		if defErr := p.downloadDeferredLocked(repoURL, branch, destPath); defErr != nil {
			return false, p.deferDownload(span, defErr)
		}
		span.SetAttributes(attribute.Bool("gitops.recloned", true))
		p.logger.Warn("pull failed with a local repository error, re-cloning",
			"dest", destPath, "error", pullErr)
		recloneErr := redactError(p.reclone(ctx, repoURL, branch, destPath))
		if recloneErr != nil {
			p.recordDownloadFailureLocked(repoURL, branch, destPath, p.clock(), recloneErr)
			span.SetStatus(codes.Error, recloneErr.Error())
			span.RecordError(recloneErr)
			return false, recloneErr
		}
		_ = p.markSynced(span, destPath, branch, false) // no error without a reset
		p.clearDownloadBackoffLocked()
		return true, nil
	}

	span.SetAttributes(attribute.String("gitops.operation", "clone"))
	// A pre-flight refusal above is never deferred: a refused URL or a bad
	// branch name is a config error, cheap to repeat, and must reach the caller
	// as itself.
	if defErr := p.downloadDeferredLocked(repoURL, branch, destPath); defErr != nil {
		return false, p.deferDownload(span, defErr)
	}
	had, _ := os.ReadDir(destPath) // an error means that there is nothing to keep
	cloneErr := p.clone(ctx, repoURL, branch, destPath)
	if cloneErr == nil {
		// A sparse clone ends in a reset already.
		cloneErr = p.markSynced(span, destPath, branch, len(had) > 0 && len(p.SparseDirs) == 0)
	}
	cloneErr = p.acceptLeftovers(span, destPath, cloneErr) // after markSynced, which a leftover must not reach
	if cloneErr = redactError(cloneErr); cloneErr != nil {
		// The whole first-clone attempt failed — the download, or the reset after
		// it: back the next attempt off, like a failed re-clone.
		p.recordDownloadFailureLocked(repoURL, branch, destPath, p.clock(), cloneErr)
		span.SetStatus(codes.Error, cloneErr.Error())
		span.RecordError(cloneErr)
	} else {
		p.clearDownloadBackoffLocked()
	}
	return cloneErr == nil, cloneErr
}

// refuseRepoURL is the one place that refuses a configured repository URL. A URL
// that the credential rule refuses is ErrRepoURLRefused, also when checkRepoURL
// refuses it too; one that only checkRepoURL refuses is not.
func (p *Puller) refuseRepoURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: it is empty", ErrRepoURLRefused)
	}
	malformed := checkRepoURL(raw)
	// What the puller would send over HTTP: a token. An SSH key is never sent so.
	_, sendsHTTP := p.auth.(http.AuthMethod)
	if err := config.CheckRepoURLCredentials(raw, sendsHTTP); err != nil {
		return fmt.Errorf("%w: %w", ErrRepoURLRefused, cmp.Or(malformed, err))
	}
	return malformed
}

// validateSparseDirs sanitizes and validates sparse directory entries.
// It rejects absolute paths and path-traversal components, and normalizes
// each entry (trailing slashes, redundant separators).
func validateSparseDirs(dirs []string) ([]string, error) {
	cleaned := make([]string, 0, len(dirs))
	for _, d := range dirs {
		d = path.Clean(d)
		if d == "." || d == "" {
			continue
		}
		if path.IsAbs(d) {
			return nil, fmt.Errorf("sparse dir must be relative, got %q", d)
		}
		if d == ".." || strings.HasPrefix(d, "../") || strings.Contains(d, "/../") {
			return nil, fmt.Errorf("sparse dir must not contain path traversal, got %q", d)
		}
		cleaned = append(cleaned, d)
	}
	return cleaned, nil
}

// savedReplaceAdvice is appended to a warning about a credential that
// was saved in an http:// remote URL: it travelled in the clear, so it has to be
// replaced rather than only removed.
const savedReplaceAdvice = "The saved credential may have been sent unencrypted; replace it."

// savedRemoteProtocol returns the protocol go-git will use for a saved remote URL:
// "http", "https", "git", or "" for anything else (ssh, scp-style, file, an
// unreadable value). It uses go-git's own endpoint parser, so no hand-written
// string rules decide what counts as plaintext here.
func savedRemoteProtocol(raw string) string {
	if raw == "" {
		return ""
	}
	ep, err := transport.NewEndpoint(raw)
	if err != nil || ep.Host == "" {
		return ""
	}
	switch ep.Protocol {
	case "http", "https", "git":
		return ep.Protocol
	}
	return ""
}

// savedCredentialScheme reports the plaintext or encrypted scheme of a saved URL
// that carries a username or password: "http", "https", "git", or "" when the
// saved URL carries no credential. An ssh login is not a credential, and neither
// is anything on an ftp:// or local URL, so both yield "".
func savedCredentialScheme(raw string) string {
	if raw == "" {
		return ""
	}
	ep, err := transport.NewEndpoint(raw)
	if err != nil || ep.Host == "" {
		return ""
	}
	if ep.User == "" && ep.Password == "" {
		return ""
	}
	switch ep.Protocol {
	case "http", "https", "git":
		return ep.Protocol
	}
	return ""
}

// savedRemotePlan is the whole decision about the URL a checkout was cloned from:
// where to fetch, whether to rewrite that URL in .git/config, and which warnings
// to log. It is computed before anything is written, because a write destroys the
// evidence the warnings are about.
type savedRemotePlan struct {
	fetchURL      string // "" = fetch from the saved origin (one case only)
	newOrigin     string // non-empty: replace the saved origin with this
	scrub         bool   // remove credentials from remote URLs
	warnStored    bool   // credentials stored, no other auth configured
	warnIgnored   bool   // saved credentials ignored, configured URL unencrypted
	warnMoved     bool   // saved origin differs from the configured URL
	adviseToken   bool   // on warnMoved: suggest setting a git token or an SSH key
	adviseReplace bool   // replace the saved credential (it may have been sent in the clear)
}

// planSavedRemote decides what a pull does about the URL in .git/config.
//
// The configured URL is used for every fetch except one: a saved https:// URL that
// carries the only credential available for the same repository. In every other
// case go-git is handed the configured URL, so the saved one cannot send anything.
//
// A saved http:// or git:// origin is rewritten to the configured URL whenever the
// configured URL is not itself unencrypted. That matters after an upgrade: older
// versions fetch from the saved origin, so leaving it in place would let a
// rollback send the new credential over a plaintext transport.
func planSavedRemote(saved, configured string, hasAuth bool) savedRemotePlan {
	plan := savedRemotePlan{fetchURL: configured, scrub: hasAuth}
	if saved == "" {
		return plan
	}
	protocol := savedRemoteProtocol(saved)
	cred := savedCredentialScheme(saved)
	moved := remoteURLDiffers(saved, configured)
	savedUnsafe := config.CheckRepoURLCredentials(saved, true) != nil
	// CloneOrPull has already refused a configured URL with a query, a fragment
	// or an unreadable value. So a refusal of the configured URL here means
	// http:// or git://.
	configuredUnencrypted := config.CheckRepoURLCredentials(configured, true) != nil

	// The only case that uses the saved URL: its https credential is the only one
	// available for this same repository.
	if cred == "https" && !hasAuth && !moved {
		plan.fetchURL = ""
	}
	// A credential saved in an http:// URL is never used again, so it is removed
	// even when another credential is configured.
	plan.scrub = hasAuth || cred == "http"
	// Rewrite only a saved plaintext origin, and only towards a configured URL
	// that is not itself plaintext. An ftp:// or unreadable saved URL is reported
	// as moved but never rewritten: nothing there could have carried the token.
	if (protocol == "http" || protocol == "git") && savedUnsafe && !configuredUnencrypted {
		plan.newOrigin = configured
	}
	plan.warnStored = cred == "https" && !hasAuth && !configuredUnencrypted
	plan.warnIgnored = cred != "" && configuredUnencrypted
	plan.warnMoved = moved
	plan.adviseToken = moved && cred != "" && !hasAuth && !configuredUnencrypted
	plan.adviseReplace = cred == "http"
	return plan
}

// writeSavedRemotes applies the plan to .git/config in one write and verifies the
// result by reading it back. go-git writes back the pre-rewrite URLs when an
// insteadOf rule matches the origin, so a write can silently do nothing; the
// read-back is what tells the two apart. It is never fatal: this version fetches
// the configured URL either way.
func (p *Puller) writeSavedRemotes(repo *git.Repository, plan savedRemotePlan, destPath string) {
	if plan.newOrigin == "" && !plan.scrub {
		return
	}
	changed, err := updateSavedRemotesFn(repo, plan.newOrigin, plan.scrub)
	if err != nil {
		p.warnSavedRemoteWriteFailed(plan, destPath, redactError(err))
		return
	}
	if !changed {
		// Nothing was written, because there was nothing to write: the origin is
		// already in the target shape, or no saved URL carried a credential. Say
		// nothing — a pull that changes nothing must not read like one that did.
		return
	}

	// Read back what is now on disk. Every URL of every remote, not just the
	// origin: a pushurl keeps its own line in .git/config, so a credential can
	// survive a write that cleaned the origin perfectly.
	after, _ := persistedOriginURL(repo)
	switch {
	case plan.newOrigin != "":
		if after != plan.newOrigin {
			p.warnSavedRemoteWriteFailed(plan, destPath,
				fmt.Errorf("the saved URL did not change after writing .git/config; check it for an insteadOf rule"))
			return
		}
		p.logger.Info("replaced the unencrypted URL saved in .git/config with the configured repository URL",
			"dest", destPath, "repo", SanitizeURL(plan.newOrigin))
		if savedRemoteCredentialsRemain(repo) {
			p.warnCredentialLeftInConfig(destPath)
		}
	case plan.scrub:
		if savedRemoteCredentialsRemain(repo) {
			p.warnCredentialLeftInConfig(destPath)
			return
		}
		p.logger.Info("removed credentials persisted in .git/config remote URL", "dest", destPath)
	}
}

// errCredentialLeftInConfig says what to do about a credential the write could not
// remove. It names no URL: one may still be sitting in the file.
var errCredentialLeftInConfig = errors.New("a remote URL in .git/config still has a username or password; " +
	"remove it by hand (check pushurl and [url] insteadOf rules)")

// savedRemoteCredentialsRemain reports whether any remote URL still carries a
// username or password, reading both views of the config because each one hides a
// different shape:
//
//   - the file's own url and pushurl lines. A pushurl keeps its own line, and an
//     insteadOf rule can hide a credentialed URL behind its target, so go-git's
//     view alone would miss both.
//   - go-git's rewritten view (cfg.Remotes). An insteadOf rule can put the
//     credential in the target, where no raw line has it.
//
// A config it cannot read counts as carrying one: an unknown state must not read
// as clean.
func savedRemoteCredentialsRemain(repo *git.Repository) bool {
	cfg, err := repo.Config()
	if err != nil || cfg.Raw == nil {
		return true
	}
	for _, sub := range cfg.Raw.Section("remote").Subsections {
		for _, key := range []string{"url", "pushurl"} {
			for _, u := range sub.Options.GetAll(key) {
				if _, auth := splitHTTPCredentials(u); auth != nil {
					return true
				}
			}
		}
	}
	for _, rc := range cfg.Remotes {
		for _, u := range rc.URLs {
			if _, auth := splitHTTPCredentials(u); auth != nil {
				return true
			}
		}
	}
	return false
}

// warnCredentialLeftInConfig reports, once per process, a credential the write could
// not remove. It always uses the credential wording: the origin may be fine and only
// a pushurl affected, so the rollback advice would be wrong.
func (p *Puller) warnCredentialLeftInConfig(destPath string) {
	p.savedRemoteWriteWarn.Do(func() {
		p.logger.Warn("could not remove credentials persisted in .git/config",
			"dest", destPath, "error", errCredentialLeftInConfig)
	})
}

// warnSavedRemoteWriteFailed reports, once per process, that .git/config could not
// be brought up to date. The wording follows the job that was due: only a rewrite
// of a saved http:// or git:// URL may talk about replacing an unencrypted URL and
// about emptying the volume, because only that case leaves an older version with a
// plaintext origin to fetch from. A credential removed from an https:// URL is
// still worth removing, but no rollback depends on it.
func (p *Puller) warnSavedRemoteWriteFailed(plan savedRemotePlan, destPath string, err error) {
	msg := "could not remove credentials persisted in .git/config"
	if plan.newOrigin != "" {
		msg = "could not replace the unencrypted URL saved in .git/config; this version does not use it, " +
			"but v0.5.0 and older would — empty the content volume before running one of them on it"
	}
	p.savedRemoteWriteWarn.Do(func() {
		p.logger.Warn(msg, "dest", destPath, "error", err)
	})
}

// updateSavedRemotesFn is updateSavedRemotes; tests replace it to exercise the
// non-fatal failure path.
var updateSavedRemotesFn = updateSavedRemotes

// pullFetch runs one fetch. It is a seam: replacing it lets a test inject an
// error that carries a credential, which is how the single redaction point at
// the top of pull()'s deferred function is pinned. Tests using it must not run
// in parallel (it is package state).
var pullFetch = func(repo *git.Repository, ctx context.Context, opts *git.FetchOptions) error {
	return repo.FetchContext(ctx, opts)
}

// SanitizeURL returns a repository URL safe to put in a log line, a span
// attribute or an error message.
//
// The guarantee is fail-closed for a value that the config check accepts: the result
// holds no part of a password (URL userinfo or SSH), non-"git" scp user, query or
// fragment. When a part of the input cannot be proven safe it is redacted, and
// over-redacting an unusual local path is a deliberate cost of that guarantee. The
// function is display-only: it is never used to fetch, clone or parse a repository,
// so redacting more than necessary cannot break a sync.
//
// The precondition (#540): the value must satisfy
// config.CheckRepoURLCredentials(raw, false) == nil — which anything that has
// passed refuseRepoURL does; otherwise use logSafeRepoURL, not SanitizeURL.
//
// Three branches, in order:
//
//  1. A "scheme://" string whose userinfo cannot be located reliably becomes
//     "scheme://[unparseable URL redacted]" (see ambiguousSchemeURL).
//  2. A hierarchical URL (it parses, has a scheme, no opaque part, a host, and
//     either userinfo or no "@" anywhere) is returned unchanged only when it has
//     no "@", "?" or "#" at all. Otherwise its userinfo, query, empty-query
//     marker and fragment are cleared, and so is an http(s) path from a "%3F" or
//     "%23" on, which go-git sends as a query.
//  3. Everything else. A password-less scp-style remote keeps its user only if
//     that is "git" ("git@host:org/repo.git"); any other is shown as
//     "[REDACTED]". Any other non-hierarchical string containing an
//     "@", "?" or "#" becomes exactly "[unparseable URL redacted]", with nothing
//     of the input kept. A plain string with none of those characters (a local
//     path, "host:path", or the empty string) is returned unchanged.
func SanitizeURL(raw string) string {
	if scheme, ok := ambiguousSchemeURL(raw); ok {
		return scheme + "://" + unparseableURLPlaceholder
	}

	u, err := url.Parse(raw)
	if hierarchicalURL(raw, u, err) {
		cut := -1
		if u.Scheme == "http" || u.Scheme == "https" {
			cut = strings.IndexAny(u.Path, "?#")
		}
		if cut < 0 && !strings.ContainsAny(raw, "@?#") {
			return raw
		}
		if cut >= 0 {
			u.Path, u.RawPath = u.Path[:cut], ""
		}
		// ForceQuery and RawFragment have to go too: "https://h/r?" parses with an
		// empty RawQuery and only a marker, and "https://h/r#" keeps an empty
		// Fragment, so clearing RawQuery and Fragment alone would echo the marker.
		u.User = nil
		u.RawQuery = ""
		u.ForceQuery = false
		u.Fragment = ""
		u.RawFragment = ""
		return u.String()
	}

	if scpRemote.MatchString(raw) {
		if !strings.HasPrefix(raw, "git@") {
			return "[REDACTED]" + raw[strings.IndexByte(raw, '@'):]
		}
		return raw
	}
	if strings.ContainsAny(raw, "@?#") {
		return unparseableURLPlaceholder
	}

	return raw
}

// hierarchicalURL reports whether raw is a URL with an authority: it parses, has a
// scheme, no opaque part and a host. It also requires either real userinfo or no "@"
// anywhere in the string: "https://user:12#w@host" parses with the host "user:12" and
// no userinfo, so without that condition the "@" would be treated as part of the
// path and echoed. In practice ambiguousSchemeURL already catches that shape; this is
// the second line of defence, and it is what keeps the branch honest if the guard is
// ever narrowed.
func hierarchicalURL(raw string, u *url.URL, parseErr error) bool {
	return parseErr == nil && u.Scheme != "" && u.Opaque == "" && u.Host != "" &&
		(u.User != nil || !strings.Contains(raw, "@"))
}

// scpRemote matches a password-less scp-style remote: user@host:path with no "@",
// "?" or "#" in the path. SanitizeURL shows only the user "git", as a token can be
// typed there. The pattern is deliberately not loosened to allow ":" in the user or
// "@?#" in the path: either would let a password through.
var scpRemote = regexp.MustCompile(`^[A-Za-z0-9._~-]+@[A-Za-z0-9.-]+:[^@?#]*$`)

const unparseableURLPlaceholder = "[unparseable URL redacted]"

// refusedURLPlaceholder stands in for a repository URL the credential rule
// refuses: a fixed string that carries no byte of the refused value.
const refusedURLPlaceholder = "[refused URL redacted]"

// logSafeRepoURL returns a repository URL for a log line or span attribute
// when the value has not been refused first (#540).
//
// For any value config.CheckRepoURLCredentials(raw, false) accepts it returns
// exactly SanitizeURL(raw); for anything that check refuses it returns exactly
// refusedURLPlaceholder, so a refused value is never echoed in any part.
//
// tokenConfigured=false is deliberate and must not be "fixed" to true: a
// configured token is not in the URL, and true would placeholder a legitimate
// dev-mode http://h/r the process accepted (sync.allow_insecure_repo, no token).
// The predicate is the transport-independent shape-safety rule, not the
// dial-time policy refuseRepoURL applies.
//
// It is display-only like SanitizeURL: never used to fetch, clone or parse.
func logSafeRepoURL(raw string) string {
	if config.CheckRepoURLCredentials(raw, false) != nil {
		return refusedURLPlaceholder
	}
	return SanitizeURL(raw)
}

// validScheme reports whether s is a URL scheme per RFC 3986 section 3.1.
func validScheme(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// ambiguousSchemeURL reports whether raw is a "scheme://" URL that either
// does not parse or has an "@" after its authority. Both happen when a
// credential holds an unescaped "/", "?", "#", "@", "%" or space:
// "https://u:12/SECRET@host" parses as host "u:12" and
// "https://u:p@ss/SECRET@host" as host "ss", each with the secret in the
// path. The credential cannot be located, so the URL must not be echoed or
// used. It also returns the scheme. Surrounding whitespace is ignored.
func ambiguousSchemeURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || !validScheme(scheme) {
		return "", false
	}
	if _, err := url.Parse(raw); err != nil {
		return scheme, true
	}
	// url.Parse ends the authority at the first "/", "?" or "#", and a
	// real userinfo "@" can only be inside it.
	if end := strings.IndexAny(rest, "/?#"); end >= 0 && strings.Contains(rest[end:], "@") {
		return scheme, true
	}
	return "", false
}

// errUnparseableRepoURL is returned instead of go-git's parse error, which
// would echo the raw URL and any credentials in it.
var errUnparseableRepoURL = errors.New("gitops: repo URL is malformed (for example an invalid host or port, " +
	"credentials that are not percent-encoded, or an \"@\" outside the credentials; encode it as %40)")

// checkRepoURL rejects ambiguous "scheme://" URLs before go-git sees them.
// scp-style SSH URLs have no scheme and are left to go-git.
func checkRepoURL(raw string) error {
	if _, ok := ambiguousSchemeURL(raw); ok {
		return errUnparseableRepoURL
	}
	return nil
}

// resolveRemote returns the URL and auth to hand to go-git. Credentials
// embedded in an http(s) URL are moved into BasicAuth so go-git never sees
// them in the URL. Explicitly configured auth (BLOGFLOW_GIT_TOKEN, SSH key)
// takes precedence over embedded credentials. With an SSH key the login name
// is the user name of the repository URL (#520), resolved per call by
// sshAuthFor; every other configuration keeps the fixed auth built at
// NewPuller.
func (p *Puller) resolveRemote(repoURL string) (string, transport.AuthMethod) {
	cleanURL, urlAuth := splitHTTPCredentials(repoURL)
	if urlAuth != nil && p.auth != nil {
		p.embeddedCredsWarn.Do(func() {
			p.logger.Warn("ignoring credentials embedded in repo URL; explicit git auth is configured",
				"url", SanitizeURL(cleanURL))
		})
	}
	if p.sshKeys != nil {
		return cleanURL, p.sshAuthFor(repoURL)
	}
	if p.auth != nil || urlAuth == nil {
		return cleanURL, p.auth
	}
	return cleanURL, urlAuth
}

// sshAuthFor returns the configured deploy key as the auth for repoURL, with
// the user name the URL carries (#520): in a user@host:path URL the part
// before the "@", in an ssh:// URL the name before the "@" without a password
// after a ":" and with percent escapes decoded, and "git" when the URL has
// none, when go-git cannot parse the value, or when the endpoint is not SSH.
// The user name is sent only to the host in the repository URL, over the SSH
// connection, and only after the host key check passes; it is never logged
// (SanitizeURL is unchanged) and the key is never re-read.
//
// Each call gets its own copy of the key: the shared object built at
// NewPuller keeps the "git" placeholder and is never mutated, so a URL
// without a user name cannot inherit the previous call's name.
func (p *Puller) sshAuthFor(repoURL string) transport.AuthMethod {
	user := "git"
	if ep, err := transport.NewEndpoint(repoURL); err == nil && ep.Protocol == "ssh" && ep.User != "" {
		user = ep.User
	}
	auth := *p.sshKeys
	auth.User = user
	return &auth
}

func (p *Puller) clone(ctx context.Context, repoURL, branch, destPath string) (retErr error) {
	tracer := otel.Tracer("github.com/khaines/blogflow/gitops")
	ctx, span := tracer.Start(ctx, "gitops.clone")
	defer func() {
		retErr = redactError(retErr)
		if retErr != nil {
			span.SetStatus(codes.Error, retErr.Error())
			span.RecordError(retErr)
		}
		span.End()
	}()
	span.SetAttributes(attribute.String("gitops.repo_url", logSafeRepoURL(repoURL)))

	p.logger.Info("cloning repository", "url", logSafeRepoURL(repoURL), "branch", branch, "dest", destPath)

	sparse := len(p.SparseDirs) > 0

	cloneURL, auth := p.resolveRemote(repoURL)
	opts := &git.CloneOptions{
		URL:           cloneURL,
		Auth:          auth,
		ReferenceName: plumbing.NewBranchReferenceName(branch),
		SingleBranch:  true,
		Depth:         p.depth,
		Tags:          git.NoTags, // content repos don't need tags
		NoCheckout:    sparse,
	}

	proxyOpts, release, fetchCap := bindSSH(ctx, cloneURL)
	defer release()
	opts.ProxyOptions = proxyOpts

	// A failed clone can leave an empty .git behind: go-git initialises the
	// repository before it fetches. Remove that stub when this call created it,
	// so a later start clones the repository afresh instead of failing on the
	// stub first. Never remove a .git that existed before the call, and touch
	// nothing else on the volume. Residual, not fixed here: a sparse clone whose
	// PlainCloneContext succeeded and whose reset failed keeps its .git (the
	// A6 repair path owns that state); a staging dir the re-clone leaves with a
	// stub is reclaimed as disposable scaffolding, never a pull target.
	_, gitBefore := os.Stat(filepath.Join(destPath, ".git"))
	repo, err := git.PlainCloneContext(ctx, destPath, false, opts)
	err = pullEnded(ctx, err)
	err = fetchCap.ended(err) // #397: name the limit if the SSH data cap was passed
	err = idleLimitError(err) // #524: keep the silence-limit text searchable
	if err != nil {
		if gitBefore != nil && errors.Is(gitBefore, fs.ErrNotExist) {
			if rmErr := vfs.removeAll(filepath.Join(destPath, ".git")); rmErr != nil {
				p.logger.Warn("could not remove the .git left by a failed clone; the next start decides from what the directory holds whether a checkout can be served",
					"dest", destPath, "error", rmErr)
			}
		}
		// No partial-pack cleanup is needed here: CloneOrPull only reaches the
		// clone path when .git is absent, so the stub removal above always runs
		// on a failed clone and takes any partial pack with it.
		return fmt.Errorf("gitops: clone %s: %w", logSafeRepoURL(repoURL), err)
	}

	if sparse {
		// The reset of a pull, not a checkout: go-git writes "posts-old" for
		// "posts" too, and the reset removes it also when it fails.
		ref, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", branch), true)
		if err == nil {
			err = p.resetCheckout(span, repo, destPath, branch, ref.Hash())
		}
		if err != nil {
			return fmt.Errorf("gitops: reset %s: %w", destPath, err)
		}
		p.logger.Info("sparse checkout applied", "dirs", p.SparseDirs)
	}

	p.logger.Info("clone complete", "url", logSafeRepoURL(repoURL))
	return nil
}

func (p *Puller) pull(ctx context.Context, repoURL, branch, destPath string, last syncedState) (_ bool, retErr error) {
	tracer := otel.Tracer("github.com/khaines/blogflow/gitops")
	ctx, span := tracer.Start(ctx, "gitops.pull")
	defer func() {
		// The single redaction point for the pull path: every error this returns
		// that carries a server or transport answer reaches CloneOrPull, the Warn
		// log, the keep-checkout error and both spans' error recording from here,
		// redacted and bounded, so nothing else may build a message from a URL or
		// a go-git error. The pre-flight refusals in CloneOrPull (an unreadable
		// repository URL, sparse dirs, a branch name) do not pass through here:
		// they are fixed operator wording that echoes no URL, so they need no
		// redaction and no bound.
		retErr = redactError(retErr)
		if retErr != nil {
			span.SetStatus(codes.Error, retErr.Error())
			span.RecordError(retErr)
		}
		span.End()
	}()

	// The host, readable: the pull path's errors carry the server's answer, not
	// the URL, so the span names the repository the way clone and reclone do.
	span.SetAttributes(attribute.String("gitops.repo_url", SanitizeURL(repoURL)))

	p.logger.Debug("pulling repository", "dest", destPath, "branch", branch)

	repo, err := git.PlainOpen(destPath)
	if err != nil {
		// Local repository state that only a fresh clone repairs.
		return false, fmt.Errorf("gitops: open repo %s: %w: %w", destPath, errLocalRepoUnusable, err)
	}

	// Record HEAD before fetch so we can detect actual content changes.
	headBefore, err := repo.Head()
	if err != nil {
		return false, fmt.Errorf("gitops: head %s: %w: %w", destPath, errLocalRepoUnusable, err)
	}

	cleanURL, auth := p.resolveRemote(repoURL)

	// One decision, taken before anything is written: a write would destroy the
	// evidence the warnings are about.
	savedURL, _ := persistedOriginURL(repo)
	plan := planSavedRemote(savedURL, cleanURL, auth != nil)

	// Warnings first, and none of them claims that anything was removed or
	// updated: the write has not happened yet.
	if plan.warnStored {
		p.persistedCredsWarn.Do(func() {
			// Origin only. A credential saved on another remote is never used,
			// because nothing fetches from another remote.
			p.logger.Warn("git credentials are stored in .git/config and no other git auth is configured; "+
				"set BLOGFLOW_GIT_TOKEN (or embed them in the repo URL) so they can be removed from disk",
				"dest", destPath)
		})
	}
	if plan.warnIgnored {
		p.persistedPlaintextWarn.Do(func() {
			msg := "ignoring credentials saved in .git/config for an unencrypted repository; " +
				"fetching from the configured URL without them — if the server requires them, " +
				"switch the repository URL to https:// or ssh://"
			if plan.adviseReplace {
				msg += " " + savedReplaceAdvice
			}
			p.logger.Warn(msg, "dest", destPath, "repo", SanitizeURL(cleanURL))
		})
	}
	if plan.warnMoved {
		// The saved URL with its userinfo stripped: after an origin rewrite it
		// equals the configured URL, and naming the same URL twice would be
		// useless. The stripped form is also what the dedupe key compares.
		stripped, _ := splitHTTPCredentials(savedURL)
		p.warnRemoteOverride(destPath, stripped, cleanURL, plan.adviseToken,
			plan.adviseReplace && !plan.warnIgnored)
	}

	// The write happens before the fetch, so a failed fetch still leaves a safe
	// origin behind: a rollback to an older version fetches from that origin.
	p.writeSavedRemotes(repo, plan, destPath)

	// Use FetchContext + hard reset instead of PullContext so we can set
	// Tags: NoTags — PullOptions does not expose a Tags field.
	if plan.warnMoved {
		span.SetAttributes(attribute.Bool("gitops.remote_override", true))
	}
	proxyOpts, release, fetchCap := bindSSH(ctx, plan.fetchURL)
	defer release()
	fetchErr := pullFetch(repo, ctx, &git.FetchOptions{
		RemoteURL:    plan.fetchURL,
		Auth:         auth,
		Depth:        p.depth,
		Tags:         git.NoTags,
		Force:        true,
		ProxyOptions: proxyOpts,
		// Named each time: the saved refspec is that of the branch cloned.
		RefSpecs: []gitconfig.RefSpec{fetchRefSpec(branch)},
	})

	switch {
	case fetchErr == nil, errors.Is(fetchErr, git.NoErrAlreadyUpToDate):
		// Whether the checkout needs a reset is decided below, not by the fetch.
	case errors.Is(fetchErr, git.NoMatchingRefSpecError{}):
		return false, fmt.Errorf("gitops: remote branch %q not found (check sync.branch): %w", branch, fetchErr)
	default:
		// A fetch only fails because of the local checkout (unreadable refs or
		// objects, a lost remote configuration) in a few cases; the classification
		// happens once in CloneOrPull. Everything else — network, DNS, revoked
		// token, remote outage, or a branch that no longer exists upstream —
		// returns with the existing checkout in place: templates, static files and
		// media are read from it on every request, so removing it would take the
		// site's content offline until a later clone succeeded, and with the poll
		// strategy that would repeat on every tick.
		fetchErr = pullEnded(ctx, fetchErr)
		fetchErr = fetchCap.ended(fetchErr) // #397/#524: name the limit if the data cap or the silence limit was passed
		fetchErr = idleLimitError(fetchErr) // #524: keep the silence-limit text searchable
		if errors.Is(fetchErr, errFetchDataLimit) || errors.Is(fetchErr, errPullIdle) {
			// The aborted fetch left a partial pack in the kept checkout; clear it
			// now instead of leaving it for the next sync. An idle cut mid-pack
			// leaves the same tmp_pack_* as a cap cut.
			p.removePartialPacks(destPath)
		}
		return false, fetchErr
	}

	// Resolve the remote tracking ref and hard-reset the worktree.
	remoteRef, err := repo.Reference(
		plumbing.NewRemoteReferenceName("origin", branch), true,
	)
	if err != nil {
		// The fetch succeeded, so the local repository is readable: a fresh
		// clone cannot repair this (it fails the same way), and retrying one on
		// every tick would only double the footprint. Loud, but not repaired.
		return false, fmt.Errorf("gitops: remote branch %q not found in %s after fetching (check sync.branch): %w",
			branch, destPath, afterFetch(err))
	}

	current := syncedState{dest: destPath, branch: branch, hash: remoteRef.Hash()}
	if current == last {
		p.synced = current
		p.logger.Debug("already up to date", "dest", destPath)
		return false, nil
	}

	// No context check from the fetch on: a reset cannot be stopped halfway.
	if err := p.resetCheckout(span, repo, destPath, branch, current.hash); err != nil {
		if err = p.acceptLeftovers(span, destPath, fmt.Errorf("gitops: reset %s: %w", destPath, afterFetch(err))); err != nil {
			return false, err
		}
	}
	span.SetAttributes(attribute.Bool("gitops.changed", true))

	if len(p.SparseDirs) > 0 {
		p.logger.Info("sparse checkout re-applied after pull", "dirs", p.SparseDirs)
	}
	if headBefore.Hash() != current.hash {
		p.logger.Info("pull complete — content updated", "dest", destPath)
	}
	return true, nil
}

// Prefixes for the directories a re-clone creates inside destPath. They live in
// the overlay's reserved namespace (overlayfs.ReservedPrefix), which refuses and
// hides every path under it, so scaffolding is never scanned or served even if a
// route ever serves the content root. The random suffix from the temp-dir call keeps
// occurrences unique, so leftovers from an interrupted swap can never be
// mistaken for the checkout.
const (
	recloneStagingPrefix = ".blogflow-reclone-"
	recloneHoldPrefix    = ".blogflow-old-"

	// reservedNamespacePrefix is overlayfs.ReservedPrefix: the namespace the
	// overlay refuses and hides. It is duplicated here so gitops does not import
	// the overlay package; TestReclonePrefixesAreReserved keeps the two equal.
	reservedNamespacePrefix = ".blogflow-"

	// swapRecordName is the swap record, written inside the staged clone's .git.
	// Git refuses ".git" path components, so a content repo cannot commit it, and
	// the record moves into the live .git in the same rename that commits the
	// swap. It is the only durable statement of what the swap was doing.
	swapRecordName  = "blogflow-swap"
	swapRecordMagic = "blogflow-swap v1"
	swapRecordEnd   = "END"

	// maxSwapRecordSize bounds the record read: it holds a handful of names.
	maxSwapRecordSize = 64 << 10
)

// swapRecord describes a re-clone swap that is in flight: the holding directory
// the previous checkout was parked in, the staging directory the new clone was
// built in, and the top-level names the staged clone adds that the live
// checkout does not have.
type swapRecord struct {
	hold    string
	staging string
	newOnly []string
}

// errInvalidSwapRecord reports a record that exists but cannot be trusted. The
// sweep turns it into a loud error and touches nothing.
var errInvalidSwapRecord = errors.New("invalid swap record")

// encodeSwapRecord serialises a record: a version magic line, then every field
// NUL-terminated, then an end sentinel. NUL cannot appear in a file name and the
// fields are read as bytes, so a name that is not valid UTF-8 round-trips, which
// is why this is not JSON. The trailing sentinel makes a truncated record
// detectable.
func encodeSwapRecord(rec swapRecord) []byte {
	var buf bytes.Buffer
	buf.WriteString(swapRecordMagic)
	buf.WriteByte('\n')
	fields := make([]string, 0, len(rec.newOnly)+3)
	fields = append(fields, rec.hold, rec.staging)
	fields = append(fields, rec.newOnly...)
	fields = append(fields, swapRecordEnd)
	for _, field := range fields {
		buf.WriteString(field)
		buf.WriteByte(0)
	}
	return buf.Bytes()
}

// decodeSwapRecord parses a record written by encodeSwapRecord.
func decodeSwapRecord(data []byte) (swapRecord, error) {
	magic, rest, ok := bytes.Cut(data, []byte("\n"))
	if !ok || string(magic) != swapRecordMagic {
		return swapRecord{}, fmt.Errorf("%w: bad magic line", errInvalidSwapRecord)
	}
	if len(rest) == 0 || rest[len(rest)-1] != 0 {
		return swapRecord{}, fmt.Errorf("%w: truncated (no terminating NUL)", errInvalidSwapRecord)
	}
	fields := strings.Split(string(rest[:len(rest)-1]), "\x00")
	if len(fields) < 3 || fields[len(fields)-1] != swapRecordEnd {
		return swapRecord{}, fmt.Errorf("%w: missing end sentinel", errInvalidSwapRecord)
	}
	fields = fields[:len(fields)-1]

	return swapRecord{hold: fields[0], staging: fields[1], newOnly: fields[2:]}, nil
}

// validateSwapRecord rejects a record whose fields could make recovery act on a
// path the engine never created: every name must be a single element, the two
// directory names must be in the re-clone's own namespace, and no name may be
// ".git" or inside the reserved namespace.
func validateSwapRecord(rec swapRecord) error {
	if err := validateScaffoldingDirName(rec.hold); err != nil {
		return fmt.Errorf("%w: holding dir: %w", errInvalidSwapRecord, err)
	}
	if err := validateScaffoldingDirName(rec.staging); err != nil {
		return fmt.Errorf("%w: staging dir: %w", errInvalidSwapRecord, err)
	}
	for _, name := range rec.newOnly {
		if err := validateCheckoutName(name); err != nil {
			return fmt.Errorf("%w: new-only name: %w", errInvalidSwapRecord, err)
		}
	}

	return nil
}

func validateScaffoldingDirName(name string) error {
	if err := validateSingleElement(name); err != nil {
		return err
	}
	if !isScaffoldingName(name) {
		return fmt.Errorf("%q is not a re-clone directory name", name)
	}

	return nil
}

func validateCheckoutName(name string) error {
	if err := validateSingleElement(name); err != nil {
		return err
	}
	if strings.EqualFold(name, ".git") {
		return fmt.Errorf("%q is not a checkout entry name", name)
	}
	if hasReservedPrefix(name) {
		return fmt.Errorf("%q is inside the reserved namespace", name)
	}

	return nil
}

// validateSingleElement rejects a name that is not one directory entry: empty,
// ".", "..", or containing a path separator. A backslash is a legal file-name
// character on the platforms that ship (Linux, macOS), so it is only rejected
// where filepath.Separator says it is a separator; rejecting it everywhere would
// make a repo that contains one impossible to re-clone.
func validateSingleElement(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%q is not a checkout entry name", name)
	}
	if strings.ContainsRune(name, '/') || strings.ContainsRune(name, filepath.Separator) {
		return fmt.Errorf("%q is not a single path element", name)
	}
	if !filepath.IsLocal(name) {
		return fmt.Errorf("%q is not a local path element", name)
	}

	return nil
}

// hasReservedPrefix reports whether name starts with the reserved namespace
// prefix, compared case-insensitively like the overlay's own policy.
func hasReservedPrefix(name string) bool {
	if len(name) < len(reservedNamespacePrefix) {
		return false
	}

	return strings.EqualFold(name[:len(reservedNamespacePrefix)], reservedNamespacePrefix)
}

// writeSwapRecord writes rec into the staging clone's .git atomically: the file
// is written and fsynced, renamed into place, and the containing directory is
// fsynced so the rename survives a power loss. It must run after the clone and
// before the first rename of the swap, and it validates the record through the
// same validator the reader uses: a record the reader would reject must never be
// written, or an interruption would stop sync with no way forward.
func writeSwapRecord(stagingDir string, rec swapRecord) error {
	if err := validateSwapRecord(rec); err != nil {
		return err
	}
	gitDir := filepath.Join(stagingDir, ".git")
	if !hasRealDir(gitDir) {
		return fmt.Errorf("staged clone has no .git directory")
	}
	final := filepath.Join(gitDir, swapRecordName)
	tmpPath := final + ".tmp"

	if writeErr := vfs.writeFile(tmpPath, encodeSwapRecord(rec), 0o600); writeErr != nil {
		_ = vfs.remove(tmpPath)

		return writeErr
	}
	if renameErr := vfs.rename(tmpPath, final); renameErr != nil {
		_ = vfs.remove(tmpPath)

		return renameErr
	}

	return vfs.syncDir(gitDir)
}

// removeSwapRecord unlinks the record inside gitDir and fsyncs the directory, so
// the removal is durable before any directory it describes is removed. A record
// that is already gone is not an error.
func removeSwapRecord(gitDir string) error {
	path := filepath.Join(gitDir, swapRecordName)
	if rmErr := vfs.remove(path); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
		return rmErr
	}

	if syncErr := vfs.syncDir(gitDir); syncErr != nil && !errors.Is(syncErr, fs.ErrNotExist) {
		return syncErr
	}

	return nil
}

// readSwapRecord reads and validates the swap record inside gitDir. ok is false
// when there is no record at all; an error means a record exists but is
// unusable, which callers must treat as a loud stop.
func readSwapRecord(gitDir string) (swapRecord, bool, error) {
	path := filepath.Join(gitDir, swapRecordName)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return swapRecord{}, false, nil
		}

		return swapRecord{}, false, err
	}
	if !info.Mode().IsRegular() {
		return swapRecord{}, false, fmt.Errorf("%w: %s is not a regular file", errInvalidSwapRecord, path)
	}
	if info.Size() > maxSwapRecordSize {
		return swapRecord{}, false, fmt.Errorf("%w: %s is %d bytes", errInvalidSwapRecord, path, info.Size())
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is inside destPath's own .git
	if err != nil {
		return swapRecord{}, false, err
	}
	rec, err := decodeSwapRecord(data)
	if err != nil {
		return swapRecord{}, false, err
	}
	if err := validateSwapRecord(rec); err != nil {
		return swapRecord{}, false, err
	}

	return rec, true, nil
}

// errLocalRepoUnusable marks a pull failure caused by local repository state —
// a .git that cannot be opened, or a HEAD that cannot be read — which a fresh
// clone repairs.
var errLocalRepoUnusable = errors.New("local repository state unusable")

// errAfterFetch marks a pull failure raised after the fetch succeeded. A
// successful fetch proves the local repository is readable, so the cause (a
// sync.branch that does not exist on the remote, or a worktree/reset failure)
// is not something a second clone repairs, and re-cloning on every poll tick
// would only double the footprint.
var errAfterFetch = errors.New("pull failed after a successful fetch")

// afterFetchError marks a pull error as raised after the fetch succeeded
// without adding its own text to the operator-facing message.
type afterFetchError struct{ err error }

func (e *afterFetchError) Error() string { return e.err.Error() }

func (e *afterFetchError) Unwrap() error { return e.err }

func (e *afterFetchError) Is(target error) bool { return target == errAfterFetch }

func afterFetch(err error) error { return &afterFetchError{err: err} }

// errCheckoutKept is wrapped into the error returned when a sync failed and the
// previous checkout was kept and is still being served. Tests assert it with
// errors.Is, so a broadened re-clone classifier cannot pass them.
var errCheckoutKept = errors.New("checkout kept")

// keepCheckoutFraming is the fixed framing of the keep-checkout message:
// the text around the destination (%s) and the inner error (%v).
const keepCheckoutFraming = "gitops: sync of %s failed, keeping the existing checkout: %v"

// keepCheckoutDestBudget is the destination length at which the message
// elides the path. It is derived, not chosen: the fixed framing (the format
// string minus its two verbs) plus this budget plus a 64-byte reserve fits
// the head of the bounded error text (maxErrorTextHead), so the inner
// message's start — the longest go-git sentinel is 24 bytes — sits inside
// the head with room to spare.
const keepCheckoutDestBudget = maxErrorTextHead -
	(len(keepCheckoutFraming) - len("%s") - len("%v")) - 64

// keepCheckoutError reports a failed sync whose existing checkout was kept.
//
// On go-git 5.19.3 the fetch is also what fails when the tracked branch no
// longer exists upstream ("couldn't find remote ref"); that is deliberate: the
// checkout is still valid and is what the site serves.
type keepCheckoutError struct {
	dest string
	err  error
}

func newKeepCheckoutError(dest string, err error) error {
	return &keepCheckoutError{dest: dest, err: err}
}

func (e *keepCheckoutError) Error() string {
	return fmt.Sprintf(keepCheckoutFraming, keepCheckoutDest(e.dest), e.err)
}

// keepCheckoutDest renders the destination in the keep-checkout message. A
// destination over keepCheckoutDestBudget — measured after the printable
// filter, which is the identity for ordinary paths — is elided to its last
// non-empty path element, and an element still over the budget is capped to
// it, so the elided destination is at most keepCheckoutDestBudget bytes for
// any path a filesystem can hold. Only the destination is rendered
// differently; the rest of the message is unchanged.
func keepCheckoutDest(dest string) string {
	dest = printableOnly(dest)
	if len(dest) <= keepCheckoutDestBudget {
		return dest
	}
	elem := "/"
	parts := strings.Split(dest, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "" {
			elem = "/" + parts[i]
			break
		}
	}
	keep := keepCheckoutDestBudget - len("…")
	if len(elem) > keep {
		start := len(elem) - keep
		for start < len(elem) && !utf8.RuneStart(elem[start]) {
			start++
		}
		elem = elem[start:]
	}
	return "…" + elem
}

func (e *keepCheckoutError) Unwrap() error { return e.err }

func (e *keepCheckoutError) Is(target error) bool { return target == errCheckoutKept }

// pullFailureNeedsReclone reports whether a failed pull was caused by local
// repository state that only a fresh clone repairs. Everything else is a
// transport, authentication, remote-side or post-fetch failure: the checkout is
// still valid and must be kept, since the site serves its content from it.
//
// Every arm is reachable from a pull failure (see reclone_test.go): open and
// HEAD failures arrive wrapped in errLocalRepoUnusable, fetch failures arrive
// as go-git errors, and post-fetch failures are excluded by errAfterFetch.
func pullFailureNeedsReclone(err error) bool {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return false // stopped, whatever the transport then reported
	case err == nil:
		return false
	case errors.Is(err, errFetchDataLimit):
		// The fetch received more data than its cap (#397): a transport failure.
		// The checkout is kept, and a re-clone would download the same oversized
		// data, so this never triggers a re-clone.
		return false
	case errors.Is(err, errAfterFetch):
		// The fetch succeeded: the repository was readable, so a clone would
		// fail the same way and looping on it would only double the footprint.
		return false
	case errors.Is(err, errLocalRepoUnusable), // .git unopenable or HEAD unreadable
		errors.Is(err, plumbing.ErrReferenceNotFound), // local refs unreadable
		errors.Is(err, dotgit.ErrEmptyRefFile),        // a ref file cut to nothing
		errors.Is(err, git.ErrRemoteNotFound),         // .git/config lost its remote
		errors.Is(err, git.ErrRepositoryNotExists),    // .git no longer a repository
		errors.Is(err, plumbing.ErrObjectNotFound):    // defensive; not observed on go-git 5.19.3
		return true
	}
	return false
}

// persistedOriginURL returns the URL recorded for the "origin" remote in
// .git/config, if there is one.
func persistedOriginURL(repo *git.Repository) (string, bool) {
	remote, err := repo.Remote("origin")
	if err != nil || remote == nil {
		return "", false
	}
	urls := remote.Config().URLs
	if len(urls) == 0 {
		return "", false
	}
	return urls[0], true
}

// remoteURLDiffers reports whether a pull must fetch from the configured URL
// rather than the one persisted at clone time. The two are compared without
// credentials so a scrub or an embedded token is not mistaken for a moved
// repository, and a bare "?" that only the saved URL still has does not count. A
// persisted URL that cannot be parsed (for example an scp-style
// "git@host:org/repo") counts as different, and the configured URL wins.
func remoteURLDiffers(persisted, configured string) bool {
	if persisted == configured {
		return false
	}
	pu, err := url.Parse(persisted)
	if err != nil {
		return true
	}
	cu, err := url.Parse(configured)
	if err != nil {
		return true
	}
	pu.User, cu.User = nil, nil
	pu.ForceQuery, cu.ForceQuery = false, false
	return pu.String() != cu.String()
}

// warnRemoteOverride logs once per URL pair that the configured URL is being
// fetched instead of the persisted one. Callers hold p.mu.
func (p *Puller) warnRemoteOverride(destPath, persisted, configured string, persistedCredsUnused, replaceAdvice bool) {
	// The key is built from the arguments as given, held in memory and never
	// logged. pull() hands this function the saved URL with its userinfo stripped,
	// so a scrub or a rotation of the saved credential does not produce a second
	// warning for the same pair of remotes.
	key := persisted + "\x00" + configured
	if p.remoteOverrideWarned[key] {
		return
	}
	if p.remoteOverrideWarned == nil {
		p.remoteOverrideWarned = make(map[string]bool)
	}
	p.remoteOverrideWarned[key] = true

	args := []any{
		"dest", destPath,
		"configured", logSafeRepoURL(configured),
		"persisted", logSafeRepoURL(persisted),
	}
	msg := "sync.repo no longer matches the URL this checkout was cloned from; fetching from the configured URL"
	if persistedCredsUnused {
		msg += ". Credentials stored only in .git/config are NOT sent to it — set BLOGFLOW_GIT_TOKEN or an SSH key for the new remote"
	}
	if replaceAdvice {
		msg += ". " + savedReplaceAdvice
	}
	p.logger.Warn(msg, args...)
}

// isNoSpace reports whether err is a wrapped ENOSPC from the filesystem.
func isNoSpace(err error) bool { return errors.Is(err, syscall.ENOSPC) }

// warnIfRecloneNoSpace warns once when a re-clone cannot stage because the
// content volume is full: a re-clone needs room for two checkouts.
func (p *Puller) warnIfRecloneNoSpace(destPath string, err error) {
	if !isNoSpace(err) {
		return
	}
	p.recloneNoSpaceWarn.Do(func() {
		p.logger.Warn("no space left on the content volume while staging a re-clone; a re-clone needs room for two checkouts — "+
			"size the claim backing the content volume (or resources.requests.ephemeral-storage for the default emptyDir) for at least twice the checkout",
			"dest", destPath, "error", err)
	})
}

// Download back-off (#376): a download that fails repeatedly — a first clone
// or a re-clone against an unreachable remote, a content volume that is full,
// or a clone cut off at the time limit — is retried with exponential back-off
// instead of on every tick. The wait is measured from the END of the failed
// attempt, so a clone that hit the time limit then waits one minute, not one
// minute from its start. One writer per content volume needs no jitter.
const (
	downloadBackoffBase = 60 * time.Second
	downloadBackoffCap  = time.Hour

	// maxBackoffExponent clamps the shift so the schedule saturates at the cap
	// without overflowing time.Duration.
	maxBackoffExponent = 7
)

// errDownloadDeferred marks a sync whose download (a first clone or a re-clone)
// BlogFlow skipped inside a back-off window left by repeated download
// failures. The error names the next attempt. The gate sits after the
// housekeeping and, on the re-clone path, after the pull attempt: leftover
// scaffolding and cut-download files may still be removed, and `.git/config`
// may be rewritten before a deferral.
var errDownloadDeferred = errors.New("gitops: download deferred after repeated failures")

// downloadDeferredError is the deferral a gated download returns. The last
// reason is already redacted and travels as text, never as a wrapped chain: a
// wrapped chain would let errors.Is see the old failure's sentinels through a
// call that downloaded nothing, and a later errors.As would re-expose it. The
// reason can end with a query-redacted URL: the second redaction pass over the
// composed text swallows the "; next attempt no earlier than <time>" tail; the
// worker still logs the time in its separate next_attempt and retry_in_ms
// fields.
type downloadDeferredError struct {
	reason  string
	nextTry time.Time
	wait    time.Duration
}

func (e *downloadDeferredError) Error() string {
	return fmt.Sprintf("%v: last attempt failed: %s; next attempt no earlier than %s",
		errDownloadDeferred, e.reason, e.nextTry.UTC().Format(time.RFC3339))
}

func (e *downloadDeferredError) Is(target error) bool { return target == errDownloadDeferred }

// clock reads the time seam. NewPuller sets p.now; a Puller constructed
// directly (as deadline_test.go does) falls back to time.Now.
func (p *Puller) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// downloadDeferredLocked reports whether the next download of this exact
// (repoURL, branch, destPath) falls inside a back-off window left by failed
// attempts. It changes no state, except that it clears a window a different
// repository, branch or destination has made irrelevant. A deferred call
// neither counts as a failure nor moves the window: only the attempts the gate
// lets through can do that.
func (p *Puller) downloadDeferredLocked(repoURL, branch, destPath string) error {
	if p.dlNotBefore.IsZero() {
		return nil
	}
	if repoURL != p.dlRepoURL || branch != p.dlBranch || destPath != p.dlDest {
		p.clearDownloadBackoffLocked()
		return nil
	}
	if !p.clock().Before(p.dlNotBefore) {
		return nil // the window has expired: attempt
	}
	return &downloadDeferredError{
		reason:  p.dlReason,
		nextTry: p.dlNotBefore,
		wait:    p.dlNotBefore.Sub(p.clock()),
	}
}

// recordDownloadFailureLocked backs the download of this exact
// (repoURL, branch, destPath) off from the end of the failed attempt. err is
// redacted here, at the one place the reason is stored: every deferred tick
// repeats it. A different repository, branch or destination is a different
// download, so its failure starts a fresh count.
func (p *Puller) recordDownloadFailureLocked(repoURL, branch, destPath string, end time.Time, err error) {
	if repoURL != p.dlRepoURL || branch != p.dlBranch || destPath != p.dlDest {
		p.dlFails = 0
	}
	p.dlFails++
	p.dlRepoURL, p.dlBranch, p.dlDest = repoURL, branch, destPath
	p.dlReason = redactError(err).Error()
	exp := p.dlFails - 1
	if exp > maxBackoffExponent {
		exp = maxBackoffExponent
	}
	wait := downloadBackoffBase << uint(exp)
	if wait > downloadBackoffCap {
		wait = downloadBackoffCap
	}
	p.dlNotBefore = end.Add(wait)
}

// clearDownloadBackoffLocked resets the back-off after a successful call.
func (p *Puller) clearDownloadBackoffLocked() {
	p.dlFails = 0
	p.dlNotBefore = time.Time{}
	p.dlReason = ""
}

// deferDownload reports a deferred download on the span and returns the error
// to hand back. The stored reason is already redacted; redactError runs again
// here as defence in depth. The span carries numbers only: the reason travels
// in the error, which the caller's log line prints.
func (p *Puller) deferDownload(span trace.Span, err error) error {
	var deferred *downloadDeferredError
	if errors.As(err, &deferred) {
		span.SetAttributes(
			attribute.Bool("gitops.download_deferred", true),
			attribute.Int64("gitops.download_deferred_wait_ms", deferred.wait.Milliseconds()),
		)
	}
	err = redactError(err)
	span.SetStatus(codes.Error, err.Error())
	span.RecordError(err)
	return err
}

// reclone replaces the checkout at destPath with a fresh clone, without ever
// removing the existing checkout first. The clone is built in a staging
// directory inside destPath and swapped in only once it is complete, so on any
// failure the previous content is still there to serve.
func (p *Puller) reclone(ctx context.Context, repoURL, branch, destPath string) (retErr error) {
	tracer := otel.Tracer("github.com/khaines/blogflow/gitops")
	ctx, span := tracer.Start(ctx, "gitops.reclone")
	defer func() {
		retErr = redactError(retErr)
		if retErr != nil {
			span.SetStatus(codes.Error, retErr.Error())
			span.RecordError(retErr)
		}
		span.End()
	}()
	span.SetAttributes(
		attribute.String("gitops.repo_url", logSafeRepoURL(repoURL)),
		attribute.String("gitops.dest", destPath),
	)

	p.logger.Info("re-cloning repository", "url", logSafeRepoURL(repoURL), "branch", branch, "dest", destPath)

	// Stage inside destPath: the parent directory is often a read-only root
	// filesystem (the content directory is a volume mounted under it), and
	// destPath itself cannot be renamed either when it is a mount point.
	stagingDir, err := vfs.mkdirTemp(destPath, recloneStagingPrefix)
	if err != nil {
		p.warnIfRecloneNoSpace(destPath, err)
		return fmt.Errorf("gitops: prepare re-clone staging dir in %s: %w", destPath, err)
	}
	// Until swapCheckout runs, a failure leaves nothing worth keeping: the staged
	// clone is incomplete. From then on the swap owns the staging dir, because a
	// retained previous checkout is only recoverable while its record inside the
	// staged .git exists.
	swapStarted := false
	defer func() {
		if retErr != nil && !swapStarted {
			if rmErr := vfs.removeAll(stagingDir); rmErr != nil {
				p.logger.Warn("could not remove the abandoned re-clone staging dir; the next sync reclaims it",
					"dest", destPath, "dir", stagingDir, "error", rmErr)
			}
		}
	}()

	if cloneErr := p.clone(ctx, repoURL, branch, stagingDir); cloneErr != nil {
		p.warnIfRecloneNoSpace(destPath, cloneErr)
		return fmt.Errorf("gitops: re-clone %s for %s: %w", logSafeRepoURL(repoURL), destPath, cloneErr)
	}

	swapStarted = true
	if swapErr := p.swapCheckout(destPath, stagingDir); swapErr != nil {
		return fmt.Errorf("gitops: swap re-cloned checkout into %s: %w", destPath, swapErr)
	}

	p.logger.Info("re-clone complete", "dest", destPath)
	return nil
}

// swapCheckout moves the clone in stagingDir (a directory inside destPath) into
// destPath, replacing its contents. Each name is parked in a holding directory
// inside destPath and immediately replaced by its staged counterpart, so the
// window in which a served name is missing is two adjacent local renames rather
// than the whole swap. The old .git is parked and the new one installed last:
// that install is the commit point, and a checkout whose .git is still in the
// staging directory was never replaced.
//
// Before the first rename it writes a swap record into the staged clone's .git
// (see swapRecord): recovery needs to know which names the swap was adding,
// because a live name that is in neither the holding dir nor staging is
// otherwise indistinguishable from an old-only name. Same-namespace entries are
// never parked or installed: they are not part of the checkout.
//
// On error the previous checkout is put back. A rollback that fails keeps the
// holding directory and the swap record so the next sync can finish the restore;
// both are reported, never swallowed.
func (p *Puller) swapCheckout(destPath, stagingDir string) (retErr error) {
	holdDir, err := vfs.mkdirTemp(destPath, recloneHoldPrefix)
	if err != nil {
		return fmt.Errorf("prepare holding dir: %w", err)
	}

	staging := filepath.Base(stagingDir)
	holding := filepath.Base(holdDir)

	parked := make([]string, 0, 8)
	installed := make([]string, 0, 8)

	// putBack restores every parked entry. It is idempotent and reports what it
	// could not restore instead of discarding the failure.
	putBack := func() error {
		var errs []error
		stuck := make([]string, 0, len(parked))
		for _, name := range parked {
			if mvErr := vfs.rename(filepath.Join(holdDir, name), filepath.Join(destPath, name)); mvErr != nil {
				stuck = append(stuck, name)
				errs = append(errs, fmt.Errorf("restore %q: %w", name, mvErr))
			}
		}
		if len(errs) > 0 {
			p.logger.Error("could not restore the previous checkout after a failed re-clone swap",
				"dest", destPath, "dir", holdDir, "entries", stuck, "error", errors.Join(errs...))
			return fmt.Errorf("restore the previous checkout kept in %s (not restored: %s): %w",
				holdDir, strings.Join(stuck, ", "), errors.Join(errs...))
		}
		return nil
	}

	// removeInstalled undoes a partial install of new entries.
	removeInstalled := func() error {
		var errs []error
		for _, name := range installed {
			if rmErr := vfs.removeAll(filepath.Join(destPath, name)); rmErr != nil {
				p.logger.Warn("could not undo a partially installed re-clone entry",
					"dest", destPath, "entry", name, "error", rmErr)
				errs = append(errs, fmt.Errorf("undo install %q: %w", name, rmErr))
			}
		}
		return errors.Join(errs...)
	}

	defer func() {
		if retErr != nil {
			// A retained parked checkout is only recoverable while its record
			// exists, so the staging dir is kept with it. When the rollback
			// emptied the holding dir there is nothing to recover: remove the
			// transition scaffolding, then the holding dir.
			if holdDirEmpty(holdDir) {
				if rmErr := vfs.removeAll(stagingDir); rmErr != nil {
					// Keep the empty holding dir: the record still names it, so
					// the next sync finds a restore it can finish instead of
					// seeing a record without its holding dir — a shape the
					// engine must never produce.
					p.logger.Warn("could not remove the abandoned re-clone staging dir; keeping its record and holding dir for the next sync",
						"dest", destPath, "dir", stagingDir, "holding", holdDir, "error", rmErr)

					return
				}
				if rmErr := vfs.remove(holdDir); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
					p.logger.Warn("could not remove the emptied holding dir",
						"dest", destPath, "dir", holdDir, "error", rmErr)
				}
				return
			}
			p.logger.Warn("keeping the previous checkout and its swap record after a failed re-clone swap; the next sync retries the restore",
				"dest", destPath, "dir", holdDir, "staging", stagingDir)
			return
		}
		// Success cleanup order: the holding dir, then the staging dir, then the
		// record (which the .git install carried into the live checkout). The
		// staging dir is removed with RemoveAll: it still holds any name the
		// swap skipped (a committed reserved-path entry), and a single unlink
		// would fail with "directory not empty" and leave it behind for good.
		holdErr := vfs.removeAll(holdDir)
		if holdErr != nil {
			p.logger.Warn("could not remove the previous checkout after re-clone",
				"dest", destPath, "dir", holdDir, "error", holdErr)
		}
		stagingErr := vfs.removeAll(stagingDir)
		if stagingErr != nil {
			p.logger.Warn("could not remove the emptied re-clone staging dir",
				"dest", destPath, "dir", stagingDir, "error", stagingErr)
		}
		if holdErr != nil || stagingErr != nil {
			// Keep the record — it moved into the live .git with the new
			// checkout — so the next sync retries the removal instead of leaving
			// the directory to be classed as foreign for good.
			p.logger.Warn("keeping the swap record after a failed cleanup; the next sync retries it",
				"dest", destPath, "record", filepath.Join(destPath, ".git", swapRecordName))

			return
		}
		if rmErr := removeSwapRecord(filepath.Join(destPath, ".git")); rmErr != nil {
			p.logger.Warn("could not remove the swap record; the next sync removes it",
				"dest", destPath, "record", filepath.Join(destPath, ".git", swapRecordName), "error", rmErr)
		}
	}()

	existing, err := os.ReadDir(destPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", destPath, err)
	}
	staged, err := os.ReadDir(stagingDir)
	if err != nil {
		return fmt.Errorf("read staging dir: %w", err)
	}

	// Names in the reserved namespace are never parked or installed: a
	// content repo can commit such a path, and it is never served, so the swap
	// leaves it alone. That also keeps this swap's own scaffolding out of the
	// name union.
	oldSet := make(map[string]bool, len(existing))
	for _, entry := range existing {
		name := entry.Name()
		if name == staging || name == holding || hasReservedPrefix(name) {
			continue
		}
		oldSet[name] = true
	}
	newSet := make(map[string]bool, len(staged))
	for _, entry := range staged {
		name := entry.Name()
		if hasReservedPrefix(name) {
			continue
		}
		newSet[name] = true
	}

	newOnly := make([]string, 0, len(newSet))
	for name := range newSet {
		if !oldSet[name] {
			newOnly = append(newOnly, name)
		}
	}
	sort.Strings(newOnly)

	// The record must be durable before the first rename: after that point the
	// live tree no longer describes the previous checkout.
	if recErr := writeSwapRecord(stagingDir, swapRecord{hold: holding, staging: staging, newOnly: newOnly}); recErr != nil {
		return fmt.Errorf("write swap record: %w", recErr)
	}

	// Park-then-install per name, in sorted order, with .git last: it is the
	// commit point, so it is the last thing that can go wrong.
	names := make([]string, 0, len(oldSet)+len(newSet))
	seen := make(map[string]bool, len(oldSet)+len(newSet))
	for name := range oldSet {
		if name != ".git" {
			names = append(names, name)
		}
		seen[name] = true
	}
	for name := range newSet {
		if name != ".git" && !seen[name] {
			names = append(names, name)
		}
		seen[name] = true
	}
	sort.Strings(names)
	if seen[".git"] {
		names = append(names, ".git")
	}

	for _, name := range names {
		if oldSet[name] {
			if parkErr := vfs.rename(filepath.Join(destPath, name), filepath.Join(holdDir, name)); parkErr != nil {
				// Undo the partial install first: restoring the parked entries
				// onto a name that is still installed fails with "file exists"
				// and would leave a mixed tree for a sync interval.
				err := fmt.Errorf("park existing entry %q: %w", name, parkErr)
				return errors.Join(err, removeInstalled(), putBack())
			}
			parked = append(parked, name)
		}
		if !newSet[name] {
			continue
		}
		if installErr := vfs.rename(filepath.Join(stagingDir, name), filepath.Join(destPath, name)); installErr != nil {
			err := fmt.Errorf("install new entry %q: %w", name, installErr)
			return errors.Join(err, removeInstalled(), putBack())
		}
		installed = append(installed, name)
	}

	return nil
}

// holdDirEmpty reports whether holdDir holds no entries, which after a failed
// swap means the rollback restored everything.
func holdDirEmpty(holdDir string) bool {
	entries, err := os.ReadDir(holdDir)
	return err != nil || len(entries) == 0
}

// reclaimScaffolding reclaims what an interrupted re-clone leaves inside
// destPath, using only facts a content repo cannot forge.
//
// Invariants. The exhaustive crash harness (swap_harness_test.go) asserts each:
//
//   - I1, no loss: while any previous-checkout entry exists only in a holding
//     dir, a valid record naming that holding dir exists.
//   - I2, no wedge: a crash at any mutation of the swap or the sweep leaves a
//     final state or one the sweep makes progress from. It converges within two
//     calls and a later CloneOrPull against a reachable remote succeeds. Only
//     tamper and ambiguity stop it: more than one record, an invalid record, or
//     — tolerated loudly — a record whose holding dir is gone.
//   - I3, exact tree: once the sweep finishes, the served tree is exactly the old
//     checkout or exactly the new one, with no engine scaffolding and no record.
//   - I4, accepted leak: a crash *inside* one RemoveAll can leave a partly
//     deleted directory that is then foreign: reported at Warn, never a wedge and
//     never a loss. The model treats a removal as one atomic operation, so this
//     is an explicit non-goal rather than a case to repair.
//
// Ownership is decided by the swap record (see swapRecord), which lives inside a
// real .git:
//
//   - a staging dir is owned when it holds a real .git or is empty;
//   - a holding dir is owned only when a record names it, or when it is empty;
//   - an empty reserved-namespace dir is owned;
//   - anything else in the namespace (non-empty dirs with no .git and no record,
//     files, symlinks) is foreign: never deleted, never restored from, never
//     counted, and reported once at Warn.
//
// A record inside a staging .git means the swap did not commit, so the parked
// checkout is restored from the holding dir the record names and then both named
// dirs are removed. A record inside the live .git means the swap committed, so
// only the named dirs are removed and the record goes with them. A staging dir
// with a real .git and no record means nothing was parked: it is deleted. More
// than one record, or a record that fails validation, is a loud error that
// touches nothing and starts no clone.
//
// The sweep assumes one writer per destPath, which CloneOrPull guarantees with
// p.mu: it deletes directories it does not own.
func (p *Puller) reclaimScaffolding(destPath string) (tolerated bool, err error) {
	entries, err := os.ReadDir(destPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("gitops: read content dir %s: %w", destPath, err)
	}

	liveGitDir := filepath.Join(destPath, ".git")

	type foundRecord struct {
		rec swapRecord
		// fromStaging is set when the record was read from a staging dir's .git.
		fromStaging bool
	}
	var records []foundRecord
	var stagingDirs []string
	var emptyDirs []string
	var foreign []string

	// Classify the namespace first so an invalid record's error can name the
	// foreign dirs: reading the live record before the scan left that list empty.
	for _, entry := range entries {
		name := entry.Name()
		if !isScaffoldingName(name) {
			continue
		}
		full := filepath.Join(destPath, name)
		info, statErr := os.Lstat(full)
		if statErr != nil {
			return false, fmt.Errorf("gitops: inspect %s: %w", full, statErr)
		}
		if !info.IsDir() {
			// A file or symlink in the namespace was not created by the engine.
			foreign = append(foreign, name)
			continue
		}
		children, readErr := os.ReadDir(full)
		if readErr != nil {
			return false, fmt.Errorf("gitops: read %s: %w", full, readErr)
		}
		if len(children) == 0 {
			// Git cannot track an empty directory, so this is engine scaffolding.
			emptyDirs = append(emptyDirs, name)
			continue
		}
		if !strings.HasPrefix(name, recloneStagingPrefix) || !hasRealDir(filepath.Join(full, ".git")) {
			foreign = append(foreign, name)
			continue
		}
		stagingDirs = append(stagingDirs, name)
		rec, ok, recErr := readSwapRecord(filepath.Join(full, ".git"))
		if recErr != nil {
			return false, p.invalidSwapRecordError(destPath, filepath.Join(full, ".git", swapRecordName), recErr, foreign)
		}
		if ok {
			records = append(records, foundRecord{rec: rec, fromStaging: true})
		}
	}

	liveRec, haveLive, liveErr := readSwapRecord(liveGitDir)
	if liveErr != nil {
		return false, p.invalidSwapRecordError(destPath, filepath.Join(liveGitDir, swapRecordName), liveErr, foreign)
	}
	if haveLive {
		records = append(records, foundRecord{rec: liveRec})
	}

	if len(records) > 1 {
		names := make([]string, 0, len(records))
		for _, r := range records {
			names = append(names, r.rec.staging)
		}
		return false, fmt.Errorf("gitops: %s holds %d swap records (%s); refusing to guess which re-clone is current — see the deployment guide's recovery procedure",
			destPath, len(records), strings.Join(names, ", "))
	}

	if len(records) == 1 {
		// The tolerated "record present, hold dir missing" state is a tamper
		// signal, not a crash state: the harness asserts no crash or error point
		// ever reaches it.
		tolerated, err = p.completeInterruptedSwap(destPath, records[0].rec, records[0].fromStaging)
		if err != nil {
			return tolerated, err
		}
	}

	// Everything owned and not named by a record is a failed attempt with
	// nothing parked, or a leftover empty dir: both are disposable.
	remaining := append(append([]string{}, stagingDirs...), emptyDirs...)
	if len(remaining) > 0 {
		if err := p.removeScaffolding(destPath, remaining); err != nil {
			return tolerated, err
		}
	}
	p.warnForeignScaffolding(destPath, foreign)

	return tolerated, nil
}

// completeInterruptedSwap finishes (or rolls back) the swap the record
// describes, then removes what the record names and the record itself.
//
// The two routes use one cleanup order, and the record is the marker that makes
// the order safe:
//
//   - restore route: restore the parked entries, unlink and fsync the staging
//     record, then remove the staging dir and the holding dir. Once the record is
//     gone the leftovers are states the disposable rules already cover (a staging
//     .git with no record, an empty dir), so a crash at any later step is
//     finished by the next sweep without another record.
//   - committed route: remove the holding dir, then the staging dir, then unlink
//     and fsync the live record. Unlinking the record first would leave a
//     non-empty holding dir with no record naming it, i.e. a full previous
//     checkout classed as foreign and leaked.
//
// A named directory that is already gone is tolerated: cleanup can be resumed
// after a crash partway through it.
func (p *Puller) completeInterruptedSwap(destPath string, rec swapRecord, fromStaging bool) (bool, error) {
	holdPath := filepath.Join(destPath, rec.hold)
	stagingPath := filepath.Join(destPath, rec.staging)

	if !fromStaging {
		// Committed: the new .git is live, so only the named dirs are removed.
		if err := p.removeScaffolding(destPath, []string{rec.hold, rec.staging}); err != nil {
			// Keep the record: it is the only evidence that these directories are
			// the engine's, so the next sync retries the removal instead of
			// leaking a full previous checkout as a foreign dir.
			p.logger.Warn("keeping the swap record after a failed cleanup; the next sync retries it",
				"dest", destPath, "error", err)

			return false, nil
		}

		return false, removeSwapRecord(filepath.Join(destPath, ".git"))
	}

	stagingGitDir := filepath.Join(stagingPath, ".git")

	if !hasRealDir(holdPath) {
		// "Record present, hold dir missing." The engine cannot produce this: the
		// record is unlinked and fsynced before either directory is removed on
		// this route, and the swap's failure cleanup keeps the (empty) holding dir
		// whenever it could not remove the staging dir that holds the record.
		// Since the record lives in
		// a real .git that content cannot write, only tamper (or a power loss on
		// an fs without ordered metadata) reaches here, and refusing would stop
		// sync — takedowns included — until someone worked on the volume by hand.
		// So tolerate it loudly: restore nothing, delete no live name, drop the
		// record and the staging dir it was found in, and let the pull bring the
		// tracked tree back to upstream.
		p.logger.Error("swap record names a holding dir that is not there; no live name is deleted, the record is dropped and the sync continues",
			"dest", destPath, "staging", stagingPath, "missing_hold", rec.hold)
		if rmErr := removeSwapRecord(stagingGitDir); rmErr != nil {
			return false, fmt.Errorf("gitops: drop the orphaned swap record in %s: %w", stagingPath, rmErr)
		}
		if err := p.removeScaffolding(destPath, []string{rec.staging}); err != nil {
			return false, err
		}

		return true, nil
	}

	if restoreErr := restoreParkedCheckout(destPath, holdPath, rec.newOnly); restoreErr != nil {
		p.logger.Error("could not restore the previous checkout parked by an interrupted re-clone; keeping it and attempting no clone",
			"dest", destPath, "dir", holdPath, "error", restoreErr)
		return false, fmt.Errorf("gitops: restore the previous checkout parked in %s by an interrupted re-clone in %s: %w",
			holdPath, destPath, restoreErr)
	}
	p.logger.Warn("restored the previous checkout parked by an interrupted re-clone",
		"dest", destPath, "dir", holdPath)

	// The restore is done: drop the record (and fsync it) before either
	// directory goes, so no crash can leave a record naming a directory that is
	// already gone.
	if rmErr := removeSwapRecord(stagingGitDir); rmErr != nil {
		return false, fmt.Errorf("gitops: remove the swap record in %s after restoring it: %w", stagingPath, rmErr)
	}
	if err := p.removeScaffolding(destPath, []string{rec.staging, rec.hold}); err != nil {
		return false, err
	}

	return false, nil
}

// invalidSwapRecordError reports a record the sweep will not act on. Its message
// names the record and the error; the log line also lists the foreign dirs seen
// so far so an operator can tell an invalid record from a committed reserved path.
func (p *Puller) invalidSwapRecordError(destPath, path string, err error, foreign []string) error {
	p.logger.Error("refusing to use an invalid swap record; touching nothing and starting no clone",
		"dest", destPath, "record", path, "foreign", foreign, "error", err)

	return fmt.Errorf("gitops: invalid swap record in %s (%s): %w", destPath, path, err)
}

// warnForeignScaffolding reports reserved-namespace entries the engine did not
// create, once per process: they are never served, and they are left alone.
func (p *Puller) warnForeignScaffolding(destPath string, foreign []string) {
	if len(foreign) == 0 {
		return
	}
	p.foreignScaffoldingWarn.Do(func() {
		p.logger.Warn("found .blogflow-* paths this engine did not create (for example committed by the content repo, or left by a crash); they are never served and are left in place",
			"dest", destPath, "dirs", foreign)
	})
}

// restoreParkedCheckout undoes a swap that did not commit. Every entry parked in
// holdDir is moved back over its live counterpart, and only the names the record
// lists as new-only are removed: a live name that is neither held nor listed in
// the record was never touched by the swap, so it is old content and stays. It is
// idempotent, so a crash during recovery is recovered on the next attempt.
func restoreParkedCheckout(destPath, holdDir string, newOnly []string) error {
	held, err := os.ReadDir(holdDir)
	if err != nil {
		return fmt.Errorf("read holding dir %s: %w", holdDir, err)
	}

	heldSet := make(map[string]bool, len(held))
	var errs []error
	for _, entry := range held {
		name := entry.Name()
		heldSet[name] = true
		live := filepath.Join(destPath, name)
		if rmErr := vfs.removeAll(live); rmErr != nil {
			errs = append(errs, fmt.Errorf("remove partially installed %q: %w", name, rmErr))
			continue
		}
		if mvErr := vfs.rename(filepath.Join(holdDir, name), live); mvErr != nil {
			errs = append(errs, fmt.Errorf("restore %q: %w", name, mvErr))
		}
	}

	for _, name := range newOnly {
		if heldSet[name] {
			continue
		}
		if rmErr := vfs.removeAll(filepath.Join(destPath, name)); rmErr != nil {
			errs = append(errs, fmt.Errorf("remove newly installed %q: %w", name, rmErr))
		}
	}

	return errors.Join(errs...)
}

// removeScaffolding deletes the named scaffolding entries inside destPath,
// logging each removal at Info and each failure at Warn. A name that is no longer
// there is not an error: cleanup can be interrupted and resumed.
func (p *Puller) removeScaffolding(destPath string, names []string) error {
	var errs []error
	for _, name := range names {
		full := filepath.Join(destPath, name)
		if _, statErr := os.Lstat(full); errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if rmErr := vfs.removeAll(full); rmErr != nil {
			p.logger.Warn("could not remove re-clone scaffolding",
				"dest", destPath, "dir", full, "error", rmErr)
			errs = append(errs, fmt.Errorf("remove %s: %w", full, rmErr))
			continue
		}
		p.logger.Info("removed re-clone scaffolding", "dest", destPath, "dir", full)
	}

	return errors.Join(errs...)
}

// partialPackName matches go-git's temp packs only: git's own have 6 characters
// after the prefix, and an operator's git may be using them.
var partialPackName = regexp.MustCompile(`^tmp_pack_[0-9]{7,}$`)

// removePartialPacks deletes the temp packs that go-git leaves in .git when a
// download is cut. Symlinked directories are left alone: they may be shared.
// A failure is only logged, because it must not stop the sync.
func (p *Puller) removePartialPacks(destPath string) {
	dir := destPath
	for _, name := range []string{".git", "objects", "pack"} {
		if dir = filepath.Join(dir, name); !hasRealDir(dir) {
			return
		}
	}
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		if e.Type().IsRegular() && partialPackName.MatchString(e.Name()) {
			err = errors.Join(err, vfs.remove(filepath.Join(dir, e.Name())))
		}
	}
	if err != nil {
		p.logger.Warn("could not remove the leftovers of a cut download; the next sync tries again",
			"dest", destPath, "error", err)
	}
}

// isScaffoldingName reports whether a top-level entry inside destPath carries one
// of the re-clone's own prefixes. It is case-sensitive on purpose: the engine
// creates lower-case names, and a differently-cased name is not something it
// wrote, so it is treated as foreign. Do not "fix" this to match
// hasReservedPrefix, which is case-insensitive because it mirrors the overlay's
// publishing policy.
func isScaffoldingName(name string) bool {
	return strings.HasPrefix(name, recloneStagingPrefix) || strings.HasPrefix(name, recloneHoldPrefix)
}

// hasRealDir reports whether path is a real directory (not a symlink), so a
// committed symlink can never be used as a restore source or as evidence that a
// swap committed.
func hasRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}
