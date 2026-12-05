//! Shared error type for gitops operations (Go wraps with `gitops: ...`).

/// A gitops failure with the Go-style `gitops:` message prefix.
#[derive(Debug)]
pub struct GitopsError {
    /// Human-readable message.
    pub message: String,
}

impl GitopsError {
    /// Builds an error from a message.
    pub fn msg(message: impl Into<String>) -> GitopsError {
        GitopsError {
            message: message.into(),
        }
    }
}

impl std::fmt::Display for GitopsError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.message)
    }
}

impl std::error::Error for GitopsError {}
