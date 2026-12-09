package handlers

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"strings"
	"sync"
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

type sha256ETagHasher struct {
	h   hash.Hash
	buf [4096]byte
}

var etagHasherPool = sync.Pool{
	New: func() any {
		return &sha256ETagHasher{h: sha256.New()}
	},
}

func (s *sha256ETagHasher) writeString(v string) {
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(v)))
	_, _ = s.h.Write(lenBuf[:])
	for v != "" {
		n := copy(s.buf[:], v)
		_, _ = s.h.Write(s.buf[:n])
		v = v[n:]
	}
}

func (s *sha256ETagHasher) writeInt(v int) {
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(v)) //nolint:gosec // G115: dims and len(inputs) are small non-negative ints
	_, _ = s.h.Write(lenBuf[:])
}

// FormatStrongETag formats a SHA-256 digest as a quoted strong HTTP ETag.
func FormatStrongETag(sum [sha256.Size]byte) string {
	var dst [66]byte
	dst[0] = '"'
	hex.Encode(dst[1:], sum[:])
	dst[65] = '"'
	return string(dst[:])
}

// EmbeddingsETag computes a deterministic strong ETag from the normalized
// /v1/embeddings request parameters and active model/cache namespace. Hashing
// request inputs rather than the serialized response avoids buffering multi-MB
// embedding payloads on the hot path while keeping miss/hit ETags identical.
func EmbeddingsETag(modelID, cacheNamespace string, dims int, encodingFormat string, inputs []string) string {
	hasher := etagHasherPool.Get().(*sha256ETagHasher)
	hasher.h.Reset()
	hasher.writeString(etagDomainEmbeddingsV2)
	hasher.writeString(modelID)
	hasher.writeString(cacheNamespace)
	hasher.writeInt(dims)
	hasher.writeString(encodingFormat)
	hasher.writeInt(len(inputs))
	for _, text := range inputs {
		hasher.writeString(text)
	}

	var sum [sha256.Size]byte
	hasher.h.Sum(sum[:0])
	etagHasherPool.Put(hasher)
	return FormatStrongETag(sum)
}

// ETagMatches reports whether any entity tag in an If-None-Match header value
// matches etag. Supports comma-separated lists, optional quotes, and "*".
func ETagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	quotedTarget := len(etag) >= 2 && etag[0] == '"' && etag[len(etag)-1] == '"'
	unquotedTarget := ""
	if quotedTarget {
		unquotedTarget = etag[1 : len(etag)-1]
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
			if trimmed == "*" || trimmed == etag || (quotedTarget && strings.Trim(trimmed, `"`) == unquotedTarget) {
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
