package embed

import "context"

// ConcurrencyLimitedEmbedder caps simultaneous calls into its inner embedder.
// Calls beyond the cap wait until a slot is free or their context is cancelled.
type ConcurrencyLimitedEmbedder struct {
	inner Embedder
	sem   chan struct{}
}

// NewConcurrencyLimitedEmbedder wraps inner with a fixed concurrency cap.
// Non-positive limits are clamped to 1; a nil inner returns nil.
func NewConcurrencyLimitedEmbedder(inner Embedder, maxConcurrent int) *ConcurrencyLimitedEmbedder {
	if inner == nil {
		return nil
	}
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	return &ConcurrencyLimitedEmbedder{
		inner: inner,
		sem:   make(chan struct{}, maxConcurrent),
	}
}

// Embed acquires a concurrency slot before calling inner.
func (c *ConcurrencyLimitedEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.sem }()
	return c.inner.Embed(ctx, texts)
}
