//! Git clone/pull operations (port of `internal/gitops/pull.go`), using
//! the `git2` crate (vendored libgit2) in place of go-git. Credentials are
//! redacted from every error before it is logged or returned.

use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use blogflow_otel::Logger;

use crate::auth::{AuthConfig, AuthMethod};
use crate::error::GitopsError;
use crate::poll::PullExecutor;
use crate::redact::redact_credentials;

/// Options for the puller.
#[derive(Debug, Clone, Default)]
pub struct PullerOptions {
    /// If non-empty, only these directories are checked out.
    pub sparse_dirs: Vec<String>,
    /// Clone/fetch depth; values < 1 clamp to 1.
    pub depth: i64,
}

/// Git clone/puller for content and theme repos.
pub struct Puller {
    auth: Arc<AuthConfig>,
    logger: Arc<Logger>,
    opts: PullerOptions,
}

impl Puller {
    /// Creates a git puller with the given auth configuration.
    pub fn new(auth: AuthConfig, logger: Arc<Logger>, opts: PullerOptions) -> Result<Puller, GitopsError> {
        auth.validate()?;
        let mut opts = opts;
        if opts.depth < 1 {
            opts.depth = 1;
        }
        Ok(Puller { auth: Arc::new(auth), logger, opts })
    }

    /// Clones the repo to `dest_path` if it doesn't exist, or pulls if it
    /// does. Returns whether content changed.
    pub fn clone_or_pull(&self, repo_url: &str, branch: &str, dest_path: &str) -> Result<bool, GitopsError> {
        check_repo_url(repo_url)?;
        let dest = PathBuf::from(dest_path);
        if dest.join(".git").exists() {
            self.pull(repo_url, branch, &dest)
                .map_err(|e| redact_error(e))
        } else {
            self.clone(repo_url, branch, &dest).map_err(|e| redact_error(e))
        }
    }

    fn clone(&self, repo_url: &str, branch: &str, dest: &Path) -> Result<bool, GitopsError> {
        let mut fetch = git2::FetchOptions::new();
        fetch.remote_callbacks(self.callbacks(branch));
        if self.opts.depth >= 1 {
            fetch.depth(self.opts.depth as i32);
        }
        let mut builder = git2::build::RepoBuilder::new();
        builder.fetch_options(fetch);
        if !branch.is_empty() {
            builder.branch(branch);
        }
        builder
            .clone(repo_url, dest)
            .map_err(|e| GitopsError::msg(redact_credentials(&e.message().to_string())))?;
        Ok(true)
    }

    fn pull(&self, _repo_url: &str, branch: &str, dest: &Path) -> Result<bool, GitopsError> {
        let repo = git2::Repository::open(dest)
            .map_err(|e| GitopsError::msg(redact_credentials(&e.message().to_string())))?;
        let head_before = repo.head().ok().map(|h| h.target()).flatten();

        let mut fetch = git2::FetchOptions::new();
        fetch.remote_callbacks(self.callbacks(branch));
        let mut remote = repo
            .find_remote("origin")
            .map_err(|e| GitopsError::msg(redact_credentials(&e.message().to_string())))?;
        let refspec = if branch.is_empty() {
            format!("+HEAD:refs/remotes/origin/HEAD")
        } else {
            format!("+refs/heads/{branch}:refs/remotes/origin/{branch}")
        };
        remote
            .fetch(&[refspec.as_str()], Some(&mut fetch), None)
            .map_err(|e| GitopsError::msg(redact_credentials(&e.message().to_string())))?;

        let target = if branch.is_empty() {
            "refs/remotes/origin/HEAD".to_string()
        } else {
            format!("refs/remotes/origin/{branch}")
        };
        let remote_oid = repo
            .revparse_single(&target)
            .map_err(|e| GitopsError::msg(redact_credentials(&e.message().to_string())))?
            .id();

        if head_before == Some(remote_oid) {
            return Ok(false);
        }

        // Fast-forward the working tree to the fetched tip.
        let mut checkout = git2::build::CheckoutBuilder::new();
        checkout.force();
        let commit = repo
            .find_commit(remote_oid)
            .map_err(|e| GitopsError::msg(redact_credentials(&e.message().to_string())))?;
        repo.checkout_tree(commit.as_object(), Some(&mut checkout))
            .map_err(|e| GitopsError::msg(redact_credentials(&e.message().to_string())))?;
        repo.set_head_detached(remote_oid)
            .map_err(|e| GitopsError::msg(redact_credentials(&e.message().to_string())))?;
        Ok(true)
    }

    fn callbacks<'a>(&self, branch: &'a str) -> git2::RemoteCallbacks<'a> {
        let auth = self.auth.clone();
        let mut callbacks = git2::RemoteCallbacks::new();
        callbacks.credentials(move |_url, username_from_url, _allowed| {
            let username = username_from_url.unwrap_or("git").to_string();
            match auth.method {
                AuthMethod::Ssh => {
                    git2::Cred::ssh_key(&username, None, Path::new(&auth.ssh_key_path), None)
                        .map_err(|e| {
                            git2::Error::from_str(&redact_credentials(&e.message().to_string()))
                        })
                }
                AuthMethod::Token => git2::Cred::userpass_plaintext("x-access-token", &auth.token),
                AuthMethod::None => git2::Cred::default(),
            }
        });
        let _ = branch;
        callbacks
    }
}

/// Validates a repo URL: rejects ambiguous "scheme://" URLs whose userinfo
/// cannot be located reliably (they would echo credentials).
fn check_repo_url(raw: &str) -> Result<(), GitopsError> {
    let trimmed = raw.trim();
    let Some((scheme, rest)) = trimmed.split_once("://") else {
        return Ok(()); // scp-style, no scheme
    };
    if !valid_scheme(scheme) {
        return Ok(());
    }
    // If an "@" appears after the authority start, the credential cannot be
    // located reliably — reject rather than echo.
    if let Some(end) = rest.find(['/', '?', '#']) {
        if rest[end..].contains('@') {
            return Err(GitopsError::msg(
                "gitops: repo URL is malformed (for example an invalid host or port, \
credentials that are not percent-encoded, or an \"@\" outside the credentials; \
encode it as %40)",
            ));
        }
    }
    Ok(())
}

fn valid_scheme(s: &str) -> bool {
    if s.is_empty() {
        return false;
    }
    s.chars().enumerate().all(|(i, c)| {
        c.is_ascii_alphabetic() || (i > 0 && (c.is_ascii_digit() || c == '+' || c == '-' || c == '.'))
    })
}

/// Wraps an error so its message has URL credentials removed.
pub fn redact_error(err: GitopsError) -> GitopsError {
    GitopsError::msg(redact_credentials(&err.message))
}

/// Implements [`PullExecutor`] for the git2-backed [`Puller`].
pub struct GitPullExecutor {
    puller: Puller,
    repo_url: String,
    branch: String,
    dest_path: String,
}

impl GitPullExecutor {
    /// Wraps a configured puller with repo details.
    pub fn new(puller: Puller, repo_url: &str, branch: &str, dest_path: &str) -> GitPullExecutor {
        GitPullExecutor {
            puller,
            repo_url: repo_url.to_string(),
            branch: branch.to_string(),
            dest_path: dest_path.to_string(),
        }
    }
}

impl PullExecutor for GitPullExecutor {
    fn clone_or_pull(&self, _repo_url: &str, _branch: &str, _dest_path: &str) -> Result<bool, GitopsError> {
        self.puller
            .clone_or_pull(&self.repo_url, &self.branch, &self.dest_path)
    }
}

/// Removes userinfo from an http(s) repo URL, returning the clean URL and
/// the extracted token (Go `splitHTTPCredentials`).
pub fn split_http_credentials(raw: &str) -> (String, Option<String>) {
    let Some((scheme, rest)) = raw.split_once("://") else {
        return (raw.to_string(), None);
    };
    if !matches!(scheme.to_lowercase().as_str(), "http" | "https") {
        return (raw.to_string(), None);
    }
    let Some(at) = rest.rfind('@') else {
        return (raw.to_string(), None);
    };
    let userinfo = &rest[..at];
    let host_part = &rest[at + 1..];
    let token = userinfo.rsplit_once(':').map(|(_, p)| p.to_string());
    let clean = format!("{scheme}://{host_part}");
    (clean, token)
}

/// Unused placeholder kept to mirror the Go `WithCloneDepth` option shape.
pub fn with_clone_depth(depth: i64) -> impl Fn(PullerOptions) -> PullerOptions {
    move |mut opts: PullerOptions| {
        opts.depth = depth.max(1);
        opts
    }
}

/// Unused placeholder mirroring Go's poll-timeout knob.
pub const DEFAULT_POLL_TIMEOUT: Duration = Duration::from_secs(120);