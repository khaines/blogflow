# Build stage. It runs on the builder's own platform and cross-compiles, so the
# Go compiler does not run under emulation. The fallback is for the classic builder
# (DOCKER_BUILDKIT=0), which sets none of the platform arguments.
FROM --platform=${BUILDPLATFORM:-linux} golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
# DATE is new in every build, so these stay below the module download.
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
# Set by BuildKit. When empty, go builds for the platform it runs on.
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
    -o /app ./cmd/blogflow

# Runtime stage — distroless, rootless, no shell
# gcr.io/distroless/static-debian12:nonroot
FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2 AS runtime
COPY --from=build /app /app
USER nonroot:nonroot
HEALTHCHECK --interval=30s --timeout=3s CMD ["/app", "healthcheck"]
ENTRYPOINT ["/app"]
