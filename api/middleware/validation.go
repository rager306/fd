// Package middleware contains gin middleware for fd v2 request validation,
// auth, rate limiting, lifecycle gating, and observability.
//
// Global middleware run outermost-first:
//  1. recovery + CORS + headers — X-Request-Id, Server, etc.
//  2. traces + metrics          — request tracing and counters/histograms
//  3. auth                      — FD_API_KEY bearer (skips /live, /ready, /health, /v1/healthcheck, /openapi.json, /docs; protects /metrics)
//  4. IP rate-limit + cache headers
//
// Route-level middleware on inference/queue endpoints run next:
//  5. validation                — body size, JSON shape, input/dimensions rules
//  6. user rate-limit           — per-user token bucket (shared by /v1/embeddings and /v1/queue)
//  7. lifecycle gate            — warmup/shutdown/capacity gates
//
// Validation runs BEFORE model/cache lookups so malformed requests fail fast
// without burning inference capacity.
package middleware

import (
	"fd-api/handlers"

	"github.com/gin-gonic/gin"
)

const (
	// maxRequestBodyBytes aliases handlers.MaxRequestBodyBytes for package tests.
	maxRequestBodyBytes = handlers.MaxRequestBodyBytes
)

// ValidateEmbeddingsRequest is a gin middleware that enforces the 10 MiB body
// cap, binds JSON into embed.EmbeddingsRequest, validates input count,
// aggregate input length, dimensions, encoding_format, and priority via the
// shared handlers.BindAndValidateEmbeddingsRequest path, and stores the
// validated request in the Gin context.
func ValidateEmbeddingsRequest() gin.HandlerFunc {
	return func(c *gin.Context) {
		req, ok := handlers.BindAndValidateEmbeddingsRequest(c)
		if !ok {
			return
		}
		c.Set(handlers.ContextKeyValidatedRequest, req)
		c.Next()
	}
}

// LimitRequestBody caps request bodies for endpoints with JSON shapes that
// validate in their handlers rather than through ValidateEmbeddingsRequest.
func LimitRequestBody() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !handlers.ApplyRequestBodyLimit(c) {
			return
		}
		c.Next()
	}
}
