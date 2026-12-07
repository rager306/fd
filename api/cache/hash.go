package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"sync"
)

const (
	// Go stack-allocates []byte(s) conversions up to 32 bytes (runtime tmpBufSize).
	// Longer inputs stream through a pooled scratch buffer so hashing 8-32 KiB
	// legal texts performs zero heap allocations without using unsafe.
	smallDigestTextLimit = 32
	digestScratchBufSize = 4096
)

type sha256Scratch struct {
	h   hash.Hash
	buf [digestScratchBufSize]byte
	sum [sha256.Size]byte
}

var sha256ScratchPool = sync.Pool{
	New: func() any {
		return &sha256Scratch{h: sha256.New()}
	},
}

// TextDigest returns the SHA-256 digest of text used as the fixed-size key for
// L1 cache entries and canonical Redis cache keys.
func TextDigest(text string) [32]byte {
	if len(text) <= smallDigestTextLimit {
		return sha256.Sum256([]byte(text))
	}
	s := sha256ScratchPool.Get().(*sha256Scratch)
	s.h.Reset()
	for off := 0; off < len(text); {
		n := copy(s.buf[:], text[off:])
		_, _ = s.h.Write(s.buf[:n])
		off += n
	}
	s.h.Sum(s.sum[:0])
	digest := s.sum
	sha256ScratchPool.Put(s)
	return digest
}

// hexDigest returns the 64-character lowercase hex encoding of digest.
func hexDigest(digest [32]byte) string {
	var dst [64]byte
	hex.Encode(dst[:], digest[:])
	return string(dst[:])
}

// shortHashDigest returns the first 12 lowercase hex characters of digest.
func shortHashDigest(digest [32]byte) string {
	var dst [12]byte
	hex.Encode(dst[:], digest[:6])
	return string(dst[:])
}

// shortHash returns the first 12 hex characters of the SHA-256 digest of
// value. The 12-char length is part of the cache-key and Redis namespace
// format, so it must stay stable.
func shortHash(value string) string {
	return shortHashDigest(TextDigest(value))
}
