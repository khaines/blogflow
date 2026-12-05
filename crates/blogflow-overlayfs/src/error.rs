//! Error types mirroring Go's `io/fs` error classes.

use std::fmt;

/// The error class of an [`FsError`], mirroring Go's sentinel errors
/// (`fs.ErrNotExist`, `fs.ErrPermission`, `fs.ErrInvalid`) plus the port's
/// read-size and cancellation classes.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[non_exhaustive]
pub enum ErrorKind {
    /// `fs.ErrNotExist` — no layer contains the path.
    NotExist,
    /// `fs.ErrPermission` — the path is refused (e.g. any `.git` component).
    Permission,
    /// `fs.ErrInvalid` — the path is not a valid fs.FS path.
    Invalid,
    /// The file exceeds the 64 MiB maximum read size.
    ReadSizeExceeded,
    /// The operation's cancellation token was cancelled (Go `context.Canceled`).
    Cancelled,
    /// Any other error (I/O failures, metric registration, ...).
    Other,
}

impl ErrorKind {
    /// The Go sentinel-error text rendered by `fs.PathError`.
    fn go_text(self) -> &'static str {
        match self {
            ErrorKind::NotExist => "file does not exist",
            ErrorKind::Permission => "permission denied",
            ErrorKind::Invalid => "invalid argument",
            ErrorKind::ReadSizeExceeded => "file exceeds maximum read size",
            ErrorKind::Cancelled => "context canceled",
            ErrorKind::Other => "error",
        }
    }
}

/// An fs.FS-style error. Carries either a `fs.PathError` shape (op + path +
/// class) or a plain message (Go's `fmt.Errorf` errors such as the
/// read-size rejection).
#[derive(Debug, Clone)]
pub struct FsError {
    kind: ErrorKind,
    path_error: Option<PathError>,
    message: String,
}

#[derive(Debug, Clone)]
struct PathError {
    op: &'static str,
    path: String,
}

impl FsError {
    /// Builds a `fs.PathError`-shaped error (Go: `&fs.PathError{Op, Path, Err}`).
    pub fn path_error(op: &'static str, path: &str, kind: ErrorKind) -> Self {
        Self {
            kind,
            path_error: Some(PathError {
                op,
                path: path.to_string(),
            }),
            message: kind.go_text().to_string(),
        }
    }

    /// Builds a plain-message error with an explicit class (Go:
    /// `fmt.Errorf(...)` errors, e.g. the maximum-read-size rejection).
    pub fn message(kind: ErrorKind, msg: impl Into<String>) -> Self {
        let message = msg.into();
        Self {
            kind,
            path_error: None,
            message,
        }
    }

    /// The error class.
    pub fn kind(&self) -> ErrorKind {
        self.kind
    }

    /// The path, when this is a `fs.PathError`-shaped error.
    pub fn path(&self) -> Option<&str> {
        self.path_error.as_ref().map(|p| p.path.as_str())
    }

    /// The operation name, when this is a `fs.PathError`-shaped error.
    pub fn op(&self) -> Option<&'static str> {
        self.path_error.as_ref().map(|p| p.op)
    }

    /// True when the error is `fs.ErrNotExist` (Go `isNotExist`).
    pub fn is_not_exist(&self) -> bool {
        self.kind == ErrorKind::NotExist
    }

    /// True when the error is `fs.ErrPermission`.
    pub fn is_permission(&self) -> bool {
        self.kind == ErrorKind::Permission
    }

    /// True when the error is `fs.ErrInvalid`.
    pub fn is_invalid(&self) -> bool {
        self.kind == ErrorKind::Invalid
    }

    /// True when the error is the maximum-read-size rejection.
    pub fn is_read_size_exceeded(&self) -> bool {
        self.kind == ErrorKind::ReadSizeExceeded
    }

    /// True when the error came from a cancelled cancellation token
    /// (Go `context.Canceled`).
    pub fn is_cancelled(&self) -> bool {
        self.kind == ErrorKind::Cancelled
    }
}

impl fmt::Display for FsError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match &self.path_error {
            Some(pe) => write!(f, "{} {}: {}", pe.op, pe.path, self.kind.go_text()),
            None => f.write_str(&self.message),
        }
    }
}

impl std::error::Error for FsError {}
