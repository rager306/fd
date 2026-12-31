package batch

import "testing"

func TestResolveMaxIngestBytes(t *testing.T) {
	const (
		mib = int64(1 << 20)
		kib = int64(1 << 10)
	)
	tests := []struct {
		name      string
		fileBytes int64
		want      int64
	}{
		{name: "non-positive", fileBytes: 0, want: 512 * mib},
		{name: "negative", fileBytes: -1, want: 512 * mib},
		{name: "tiny floor", fileBytes: 1024, want: 64 * kib},
		{name: "small file scaled", fileBytes: 1 * mib, want: 4 * mib},
		{name: "medium file scaled", fileBytes: 64 * mib, want: 256 * mib},
		{name: "default file scaled", fileBytes: DefaultMaxFileBytes, want: 800 * mib},
		{name: "at ceiling quarter", fileBytes: 128 * mib, want: 512 * mib},
		{name: "above ceiling quarter", fileBytes: 200 * mib, want: 800 * mib},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveMaxIngestBytes(tc.fileBytes); got != tc.want {
				t.Fatalf("ResolveMaxIngestBytes(%d) = %d, want %d", tc.fileBytes, got, tc.want)
			}
		})
	}
}

func TestConfigNormalizedMaxIngestBytes(t *testing.T) {
	const (
		mib = int64(1 << 20)
		kib = int64(1 << 10)
	)
	tests := []struct {
		name  string
		cfg   Config
		want  int64
		wantF int64
	}{
		{name: "explicit preserved", cfg: Config{MaxFileBytes: 256, MaxIngestBytes: 128}, want: 128, wantF: 256},
		{name: "default file and ingest", cfg: Config{}, want: 800 * mib, wantF: DefaultMaxFileBytes},
		{name: "one mib file scaled", cfg: Config{MaxFileBytes: 1 * mib}, want: 4 * mib, wantF: 1 * mib},
		{name: "64 mib file scaled", cfg: Config{MaxFileBytes: 64 * mib}, want: 256 * mib, wantF: 64 * mib},
		{name: "tiny file floor", cfg: Config{MaxFileBytes: 1024}, want: 64 * kib, wantF: 1024},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.cfg.Normalized()
			if got.MaxIngestBytes != tc.want {
				t.Fatalf("MaxIngestBytes = %d, want %d", got.MaxIngestBytes, tc.want)
			}
			if got.MaxFileBytes != tc.wantF {
				t.Fatalf("MaxFileBytes = %d, want %d", got.MaxFileBytes, tc.wantF)
			}
		})
	}
}
