package embed

import "testing"

var benchmarkEncodedEmbedding string

func benchmarkEncodeEmbeddingBase64(b *testing.B, dim int) {
	b.Helper()
	vec := make([]float32, dim)
	for i := range vec {
		vec[i] = float32(i)*0.001 - 0.5
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchmarkEncodedEmbedding = EncodeEmbedding(vec, EncodingFormatBase64)
	}
}

func BenchmarkEncodeEmbeddingBase64_1024(b *testing.B) {
	benchmarkEncodeEmbeddingBase64(b, 1024)
}

func BenchmarkEncodeEmbeddingBase64_512(b *testing.B) {
	benchmarkEncodeEmbeddingBase64(b, 512)
}
