# Build stage
FROM golang:1.27-alpine AS builder

WORKDIR /app

# Install dependencies
RUN apk add --no-cache git ca-certificates

# Copy shared packages first (for layer caching)
COPY pkg/ ./pkg/

# Copy analyzer module
COPY src/analyzer/ ./src/analyzer/

# Build the binary (GOWORK=off to use replace directives in go.mod)
WORKDIR /app/src/analyzer
# VERSION comes from the repo VERSION file via --build-arg (scripts/ci);
# default "dev" keeps local builds honest instead of faking a semver.
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN GOWORK=off CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -ldflags="-w -s -X main.version=${VERSION}" \
    -o /analyzer .

# Create a writable config directory for non-root runtime user (65534:65534)
RUN mkdir -p /data/hetu && chown 65534:65534 /data/hetu

# Runtime stage
FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder --chown=65534:65534 /data/hetu /data/hetu
COPY --from=builder /analyzer /analyzer

USER 65534:65534

EXPOSE 8081 9091

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD ["/analyzer", "-healthcheck"]

ENTRYPOINT ["/analyzer"]
