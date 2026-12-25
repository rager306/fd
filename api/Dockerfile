# Stage 1: Build static binary
# Dual-version policy: api/go.mod pins minimum Go 1.26.12 (tested by CI);
# container builders track Go 1.27.5 for jsonv2 coverage and security fixes.
FROM golang:1.27.5-alpine AS builder
RUN apk add --no-cache git ca-certificates
WORKDIR /app

# Dependencies
COPY go.mod go.sum ./
RUN go mod download

# Source
COPY . .

ARG VERSION=dev
ARG BUILD_HASH=unknown
ARG BUILD_DATE=unknown

# Build — static binary (no CGO, no libc deps) and empty writable batch dir
RUN install -d -m 0700 -o 65532 -g 65532 /var/lib/fd/batches && \
    CGO_ENABLED=0 GOOS=linux go build \
    -tags=go_json \
    -ldflags="-s -w -X main.Version=${VERSION} -X main.BuildHash=${BUILD_HASH} -X main.BuildDate=${BUILD_DATE}" \
    -trimpath \
    -o /app/api .

# Stage 2: Runtime (minimal shell-less non-root scratch image)
FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /app/api /api
COPY --from=builder --chown=65532:65532 /var/lib/fd /var/lib/fd
USER 65532:65532
ENV GIN_MODE=release
HEALTHCHECK --interval=5s --timeout=5s --start-period=10s --retries=10 CMD ["/api", "-healthcheck"]
ENTRYPOINT ["/api"]
