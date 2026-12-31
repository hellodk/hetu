# Build stage
FROM golang:1.27-alpine AS builder

# BUILD_TAGS: set to "nolblogs" to exclude AWS SDK and reduce binary size by ~7 MB
ARG BUILD_TAGS=""

WORKDIR /app

# Install dependencies
RUN apk add --no-cache git ca-certificates

# Copy shared packages first (for layer caching)
COPY pkg/ ./pkg/

# Copy collector module
COPY src/collector/ ./src/collector/

# Build the binary (GOWORK=off to use replace directives in go.mod)
WORKDIR /app/src/collector
# VERSION comes from the repo VERSION file via --build-arg (scripts/ci).
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN GOWORK=off CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -tags "${BUILD_TAGS}" \
    -ldflags="-w -s -X main.version=${VERSION}" \
    -o /collector .

# Runtime stage
FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /collector /collector

USER 65534:65534

EXPOSE 8080 9090

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/collector", "-healthcheck"]

ENTRYPOINT ["/collector"]
