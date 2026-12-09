// Package embed encodes and decodes embedding vectors for the OpenAI v1 encoding_format field (float array or base64 float32 LE bytes).
package embed

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
)

const (
	// maxStackBase64Bytes covers canonical 1024-d float32 vectors (4096 bytes)
	// and smaller truncations (512-d = 2048 bytes) without heap scratch slices.
	maxStackBase64Bytes   = 1024 * 4
	maxStackBase64Encoded = ((maxStackBase64Bytes + 2) / 3) * 4
)

// Encoding format constants. Used by /v1/embeddings and /embeddings/batch
// to choose between float arrays and base64-encoded float32 LE bytes.
// Base64 saves ~30% bandwidth (4 bytes float32 → ~5.4 chars base64 per
// element vs ~14 chars for JSON-encoded float).
const (
	EncodingFormatFloat  = "float"
	EncodingFormatBase64 = "base64"
)

// EncodeEmbedding serializes an embedding vector in the requested format.
// `format` is one of EncodingFormatFloat or EncodingFormatBase64; the empty
// string defaults to float. Any other value returns the float form (callers
// should validate format before calling).
func EncodeEmbedding(emb []float32, format string) string {
	if format == EncodingFormatBase64 {
		rawLen := len(emb) * 4
		if rawLen <= maxStackBase64Bytes {
			var raw [maxStackBase64Bytes]byte
			encodeFloat32SliceLE(raw[:rawLen], emb)
			var encoded [maxStackBase64Encoded]byte
			encLen := base64.StdEncoding.EncodedLen(rawLen)
			base64.StdEncoding.Encode(encoded[:encLen], raw[:rawLen])
			return string(encoded[:encLen])
		}
		return base64.StdEncoding.EncodeToString(Float32SliceToBytes(emb))
	}
	b, _ := json.Marshal(emb)
	return string(b)
}

func encodeFloat32SliceLE(dst []byte, slice []float32) {
	for i, v := range slice {
		binary.LittleEndian.PutUint32(dst[i*4:], math.Float32bits(v))
	}
}

// Float32SliceToBytes converts a float32 slice to a little-endian byte
// slice suitable for base64 encoding. Length must equal len(slice)*4.
func Float32SliceToBytes(slice []float32) []byte {
	b := make([]byte, len(slice)*4)
	encodeFloat32SliceLE(b, slice)
	return b
}

// BytesToFloat32Slice is the inverse of Float32SliceToBytes, used by tests
// and any future decode path (e.g. /v1/embeddings echo for symmetry).
func BytesToFloat32Slice(b []byte) []float32 {
	if len(b)%4 != 0 {
		return nil
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		bits := binary.LittleEndian.Uint32(b[i*4:])
		out[i] = math.Float32frombits(bits)
	}
	return out
}
