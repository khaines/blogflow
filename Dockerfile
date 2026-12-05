# Build stage — cargo workspace, static musl ELF
# The rustup-managed toolchain is pinned by .rust-toolchain.toml.
FROM rust:1.100.1-slim-bookworm AS build
WORKDIR /src
# Vendored libgit2 (git2 crate) with vendored OpenSSL needs a C toolchain,
# plus perl/make for the OpenSSL source build, for the musl target.
RUN apt-get update \
    && apt-get install -y --no-install-recommends musl-tools cmake perl make \
    && rm -rf /var/lib/apt/lists/* \
    && rustup target add x86_64-unknown-linux-musl
COPY Cargo.toml Cargo.lock .rust-toolchain.toml ./
COPY crates ./crates
COPY defaults ./defaults
# Precompile the dependency tree (vendored OpenSSL, libgit2, tokio, …)
# without the version-injection env, so version bumps only recompile the
# blogflow-cli crate instead of the whole tree.
RUN cargo build --workspace --release --target x86_64-unknown-linux-musl
# Version injection — blogflow-cli's build.rs reruns on these env changes.
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
ENV BLOGFLOW_VERSION=${VERSION} \
    BLOGFLOW_COMMIT=${COMMIT} \
    BLOGFLOW_DATE=${DATE}
RUN cargo build --workspace --release --target x86_64-unknown-linux-musl \
    && cp target/x86_64-unknown-linux-musl/release/blogflow /app

# Runtime stage — distroless, rootless, no shell
# gcr.io/distroless/static-debian12:nonroot
FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2 AS runtime
COPY --from=build /app /app
USER nonroot:nonroot
HEALTHCHECK --interval=30s --timeout=3s CMD ["/app", "healthcheck"]
ENTRYPOINT ["/app"]