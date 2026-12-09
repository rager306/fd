package handlers

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
)

const (
	// HeaderETag is the HTTP entity-tag response header.
	HeaderETag = "ETag"
	// HeaderIfNoneMatch is the HTTP conditional revalidation request header.
	HeaderIfNoneMatch = "If-None-Match"
	// HeaderCacheControl is the HTTP cache directive response header.
	HeaderCacheControl = "Cache-Control"
	// CacheControlPrivate restricts caching of authenticated responses to the
	// caller's private cache while allowing ETag revalidation.
	CacheControlPrivate = "private, max-age=86400"

	etagDomainEmbeddingsV2 = "fd-emb-v2"
)

// EmbeddingsETag computes a deterministic strong ETag from the normalized
// /v1/embeddings request parameters and active model/cache namespace. Hashing
// request inputs rather than the serialized response avoids buffering multi-MB
// embedding payloads on the hot path while keeping miss/hit ETags identical.
func EmbeddingsETag(modelID, cacheNamespace string, dims int, encodingFormat string, inputs []string) string {
	h := sha256.New()
	var lenBuf [8]byte
	writeField := func(s string) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(s))
	}
	writeInt := func(v int) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(v)) //nolint:gosec // G115: dims and len(inputs) are small non-negative ints
		_, _ = h.Write(lenBuf[:])
	}

	writeField(etagDomainEmbeddingsV2)
	writeField(modelID)
	writeField(cacheNamespace)
	writeInt(dims)
	writeField(encodingFormat)
	writeInt(len(inputs))
	for _, text := range inputs {
		writeField(text)
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	var dst [66]byte
	dst[0] = '"'
	hex.Encode(dst[1:], sum[:])
	dst[65] = '"'
	return string(dst[:])
}

// ETagMatches reports whether any entity tag in an If-None-Match header value
// matches etag. Supports comma-separated lists, optional quotes, and "*".
func ETagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	start := 0
	for {
		idx := strings.IndexByte(ifNoneMatch[start:], ',')
		var candidate string
		if idx == -1 {
			candidate = ifNoneMatch[start:]
		} else {
			candidate = ifNoneMatch[start : start+idx]
		}

		trimmed := strings.TrimSpace(candidate)
		if trimmed != "" {
			if trimmed == "*" || trimmed == etag || `"`+strings.Trim(trimmed, `"`)+`"` == etag {
				return true
			}
		}

		if idx == -1 {
			break
		}
		start = start + idx + 1
	}
	return false
}
