# Stage 1: Build static binary
FROM golang:1.27.4-alpine AS builder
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

# Build — static binary (no CGO, no libc deps)
RUN CGO_ENABLED=0 GOOS=linux go build \
    -tags=go_json \
    -ldflags="-s -w -X main.Version=${VERSION} -X main.BuildHash=${BUILD_HASH} -X main.BuildDate=${BUILD_DATE}" \
    -trimpath \
    -o /app/api .

# Stage 2: Runtime (minimal shell-less non-root scratch image)
FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /app/api /api
USER 65532:65532
ENV GIN_MODE=release
HEALTHCHECK --interval=5s --timeout=5s --start-period=10s --retries=10 CMD ["/api", "-healthcheck"]
ENTRYPOINT ["/api"]
