package embedkit

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"fd-api/embed"
)

var (
	_ Cache          = (*recordingCache)(nil)
	_ embed.Embedder = (*recordingEmbedder)(nil)
)

type testContextKey struct{}

type embedStep struct {
	vectors [][]float32
	err     error
}

type recordingEmbedder struct {
	mu    sync.Mutex
	calls [][]string
	steps []embedStep
	fn    func(ctx context.Context, call int, texts []string) ([][]float32, error)
}

func (e *recordingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	call := len(e.calls)
	e.calls = append(e.calls, slices.Clone(texts))
	e.mu.Unlock()
	if e.fn != nil {
		return e.fn(ctx, call, texts)
	}
	if call < len(e.steps) {
		step := e.steps[call]
		if step.err != nil {
			return nil, step.err
		}
		return cloneVectors(step.vectors), nil
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{float32(i + 1)}
	}
	return out, nil
}

func (e *recordingEmbedder) callTexts() [][]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]string, len(e.calls))
	for i, call := range e.calls {
		out[i] = slices.Clone(call)
	}
	return out
}

type recordedGet struct {
	keys []string
	dim  int
}

type recordedSet struct {
	keys    []string
	dim     int
	vectors [][]float32
}

type recordingCache struct {
	mu    sync.Mutex
	gets  []recordedGet
	sets  []recordedSet
	getFn func(ctx context.Context, keys []string, dim int) map[int][]float32
	setFn func(ctx context.Context, keys []string, dim int, vectors [][]float32)
}

func (c *recordingCache) GetManyIfPresent(ctx context.Context, keys []string, dim int) map[int][]float32 {
	c.mu.Lock()
	c.gets = append(c.gets, recordedGet{keys: slices.Clone(keys), dim: dim})
	fn := c.getFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, keys, dim)
	}
	return nil
}

func (c *recordingCache) SetMany(ctx context.Context, keys []string, dim int, embs [][]float32) {
	c.mu.Lock()
	c.sets = append(c.sets, recordedSet{keys: slices.Clone(keys), dim: dim, vectors: cloneVectors(embs)})
	fn := c.setFn
	c.mu.Unlock()
	if fn != nil {
		fn(ctx, keys, dim, embs)
	}
}

func (c *recordingCache) getCalls() []recordedGet {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]recordedGet, len(c.gets))
	for i, get := range c.gets {
		out[i] = recordedGet{keys: slices.Clone(get.keys), dim: get.dim}
	}
	return out
}

func (c *recordingCache) setCalls() []recordedSet {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]recordedSet, len(c.sets))
	for i, set := range c.sets {
		out[i] = recordedSet{keys: slices.Clone(set.keys), dim: set.dim, vectors: cloneVectors(set.vectors)}
	}
	return out
}

func cloneVectors(vectors [][]float32) [][]float32 {
	if vectors == nil {
		return nil
	}
	out := make([][]float32, len(vectors))
	for i, vector := range vectors {
		out[i] = slices.Clone(vector)
	}
	return out
}

func cloneChunk(chunk Chunk) Chunk {
	return Chunk{
		Indices: slices.Clone(chunk.Indices),
		Texts:   slices.Clone(chunk.Texts),
		Vectors: cloneVectors(chunk.Vectors),
		Elapsed: chunk.Elapsed,
	}
}

func markerVectors(texts []string, markers map[string][]float32) [][]float32 {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = slices.Clone(markers[text])
	}
	return out
}

func equalVectors(a, b [][]float32) bool {
	return slices.EqualFunc(a, b, slices.Equal)
}

func equalTextGroups(a, b [][]string) bool {
	return slices.EqualFunc(a, b, slices.Equal)
}

func equalIntGroups(a, b [][]int) bool {
	return slices.EqualFunc(a, b, slices.Equal)
}

func TestRunDiscardVectors(t *testing.T) {
	cache := &recordingCache{}
	resolved := 0
	setsAtResolve := -1
	got, err := Run(context.Background(), &recordingEmbedder{}, cache, []string{"aa", "b"}, Policy{
		ChunkSize:      2,
		DiscardVectors: true,
		OnChunkResolved: func(chunk Chunk) {
			resolved += len(chunk.Vectors)
			setsAtResolve = len(cache.setCalls())
		},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if got != nil {
		t.Fatalf("Run vectors = %v, want nil when DiscardVectors is set", got)
	}
	if resolved != 2 {
		t.Fatalf("resolved vectors = %d, want 2", resolved)
	}
	if setsAtResolve != 1 {
		t.Fatalf("cache writes at resolve = %d, want 1", setsAtResolve)
	}
	sets := cache.setCalls()
	if len(sets) != 1 || !slices.Equal(sets[0].keys, []string{"aa", "b"}) {
		t.Fatalf("cache sets = %+v, want one backfill of the chunk texts", sets)
	}
}

type doneCanceledContext struct {
	parent context.Context
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	err    error
}

func newDoneCanceledContext(parent context.Context) *doneCanceledContext {
	return &doneCanceledContext{parent: parent, done: make(chan struct{})}
}

func (c *doneCanceledContext) Deadline() (time.Time, bool) { return c.parent.Deadline() }

func (c *doneCanceledContext) Done() <-chan struct{} {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = context.Canceled
		c.mu.Unlock()
		close(c.done)
	})
	return c.done
}

func (c *doneCanceledContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *doneCanceledContext) Value(key any) any { return c.parent.Value(key) }

func TestRunInsertionOrder(t *testing.T) {
	ctx := context.Background()
	texts := []string{"ccc", "a", "bb"}
	markers := map[string][]float32{"ccc": {3}, "a": {1}, "bb": {2}}
	embedder := &recordingEmbedder{fn: func(_ context.Context, _ int, chunkTexts []string) ([][]float32, error) {
		return markerVectors(chunkTexts, markers), nil
	}}
	var chunks []Chunk
	got, err := Run(ctx, embedder, &recordingCache{}, texts, Policy{
		Order:         Insertion,
		ChunkSize:     2,
		ChunkFallback: 2,
		Validate: func(chunk Chunk) error {
			chunks = append(chunks, cloneChunk(chunk))
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	wantCalls := [][]string{{"ccc", "a"}, {"bb"}}
	if calls := embedder.callTexts(); !equalTextGroups(calls, wantCalls) {
		t.Fatalf("embed calls = %v, want %v", calls, wantCalls)
	}
	wantVectors := [][]float32{{3}, {1}, {2}}
	if !equalVectors(got, wantVectors) {
		t.Fatalf("Run() vectors = %v, want %v", got, wantVectors)
	}
	if len(chunks) != 2 {
		t.Fatalf("Validate calls = %d, want 2", len(chunks))
	}
	wantIndices := [][]int{{0, 1}, {2}}
	gotIndices := [][]int{chunks[0].Indices, chunks[1].Indices}
	if !equalIntGroups(gotIndices, wantIndices) {
		t.Fatalf("chunk indices = %v, want %v", gotIndices, wantIndices)
	}
	if !equalTextGroups([][]string{chunks[0].Texts, chunks[1].Texts}, wantCalls) {
		t.Fatalf("chunk texts = %v, want %v", [][]string{chunks[0].Texts, chunks[1].Texts}, wantCalls)
	}
	if !equalVectors(chunks[0].Vectors, [][]float32{{3}, {1}}) || !equalVectors(chunks[1].Vectors, [][]float32{{2}}) {
		t.Fatalf("chunk vectors = %v / %v, want %v / %v", chunks[0].Vectors, chunks[1].Vectors, [][]float32{{3}, {1}}, [][]float32{{2}})
	}
}

func TestRunLengthStableOrder(t *testing.T) {
	ctx := context.Background()
	texts := []string{"ccc", "a", "bb", "d", "cc"}
	markers := map[string][]float32{"ccc": {0}, "a": {1}, "bb": {2}, "d": {3}, "cc": {4}}
	embedder := &recordingEmbedder{fn: func(_ context.Context, _ int, chunkTexts []string) ([][]float32, error) {
		return markerVectors(chunkTexts, markers), nil
	}}
	var chunks []Chunk
	got, err := Run(ctx, embedder, &recordingCache{}, texts, Policy{
		Order:         LengthStable,
		ChunkSize:     2,
		ChunkFallback: 2,
		Validate: func(chunk Chunk) error {
			chunks = append(chunks, cloneChunk(chunk))
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	wantCalls := [][]string{{"a", "d"}, {"bb", "cc"}, {"ccc"}}
	if calls := embedder.callTexts(); !equalTextGroups(calls, wantCalls) {
		t.Fatalf("embed calls = %v, want %v", calls, wantCalls)
	}
	wantVectors := [][]float32{{0}, {1}, {2}, {3}, {4}}
	if !equalVectors(got, wantVectors) {
		t.Fatalf("Run() vectors = %v, want %v", got, wantVectors)
	}
	if len(chunks) != 3 {
		t.Fatalf("Validate calls = %d, want 3", len(chunks))
	}
	wantIndices := [][]int{{1, 3}, {2, 4}, {0}}
	gotIndices := [][]int{chunks[0].Indices, chunks[1].Indices, chunks[2].Indices}
	if !equalIntGroups(gotIndices, wantIndices) {
		t.Fatalf("chunk indices = %v, want %v", gotIndices, wantIndices)
	}
	gotTexts := [][]string{chunks[0].Texts, chunks[1].Texts, chunks[2].Texts}
	if !equalTextGroups(gotTexts, wantCalls) {
		t.Fatalf("chunk texts = %v, want %v", gotTexts, wantCalls)
	}
	wantChunkVectors := [][][]float32{
		{{1}, {3}},
		{{2}, {4}},
		{{0}},
	}
	for i, want := range wantChunkVectors {
		if !equalVectors(chunks[i].Vectors, want) {
			t.Fatalf("chunk %d vectors = %v, want %v", i, chunks[i].Vectors, want)
		}
	}
}

func TestNormalizeChunkSize(t *testing.T) {
	cases := []struct {
		name     string
		size     int
		fallback int
		want     int
	}{
		{name: "negative uses fallback", size: -3, fallback: 4, want: 4},
		{name: "zero uses fallback", size: 0, fallback: 4, want: 4},
		{name: "above max uses fallback", size: MaxChunkSize + 1, fallback: 4, want: 4},
		{name: "one is kept", size: 1, fallback: 7, want: 1},
		{name: "middle is kept", size: 16, fallback: 7, want: 16},
		{name: "max is kept", size: MaxChunkSize, fallback: 7, want: MaxChunkSize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeChunkSize(tc.size, tc.fallback); got != tc.want {
				t.Fatalf("NormalizeChunkSize(%d, %d) = %d, want %d", tc.size, tc.fallback, got, tc.want)
			}
		})
	}
}

func TestRunChunkSizing(t *testing.T) {
	t.Run("uses configured chunk size", func(t *testing.T) {
		ctx := context.Background()
		texts := []string{"a", "b", "c", "d", "e"}
		embedder := &recordingEmbedder{}
		var chunks []Chunk
		got, err := Run(ctx, embedder, &recordingCache{}, texts, Policy{
			ChunkSize:     2,
			ChunkFallback: 5,
			Validate: func(chunk Chunk) error {
				chunks = append(chunks, cloneChunk(chunk))
				return nil
			},
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if len(got) != len(texts) {
			t.Fatalf("Run() vectors len = %d, want %d", len(got), len(texts))
		}
		wantCalls := [][]string{{"a", "b"}, {"c", "d"}, {"e"}}
		if calls := embedder.callTexts(); !equalTextGroups(calls, wantCalls) {
			t.Fatalf("embed calls = %v, want %v", calls, wantCalls)
		}
		if len(chunks) != 3 {
			t.Fatalf("Validate calls = %d, want 3", len(chunks))
		}
		wantIndices := [][]int{{0, 1}, {2, 3}, {4}}
		gotIndices := [][]int{chunks[0].Indices, chunks[1].Indices, chunks[2].Indices}
		if !equalIntGroups(gotIndices, wantIndices) {
			t.Fatalf("chunk indices = %v, want %v", gotIndices, wantIndices)
		}
	})

	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "negative falls back", size: -1},
		{name: "zero falls back", size: 0},
		{name: "above max falls back", size: MaxChunkSize + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), testContextKey{}, tc.name)
			texts := []string{"a", "b", "c", "d", "e"}
			embedder := &recordingEmbedder{}
			_, err := Run(ctx, embedder, &recordingCache{}, texts, Policy{
				ChunkSize:     tc.size,
				ChunkFallback: 2,
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			wantCalls := [][]string{{"a", "b"}, {"c", "d"}, {"e"}}
			if calls := embedder.callTexts(); !equalTextGroups(calls, wantCalls) {
				t.Fatalf("embed calls = %v, want %v", calls, wantCalls)
			}
		})
	}
}

func TestLookup(t *testing.T) {
	t.Run("nil cache yields no hits", testLookupNilCache)
	t.Run("empty keys yield no hits without a cache call", testLookupEmptyKeys)
	t.Run("zero page size fetches all keys once", testLookupSingleFetch)
	t.Run("pages in order and filters hits", testLookupPagesInOrderFilterHits)
}

func testLookupNilCache(t *testing.T) {
	hits := Lookup(context.Background(), nil, []string{"a", "b"}, LookupPolicy{Dim: CanonicalDim})
	if len(hits) != 0 {
		t.Fatalf("Lookup() = %v, want no hits", hits)
	}
}

func testLookupEmptyKeys(t *testing.T) {
	cache := &recordingCache{getFn: func(context.Context, []string, int) map[int][]float32 {
		return map[int][]float32{0: {1}}
	}}
	hits := Lookup(context.Background(), cache, []string{}, LookupPolicy{PageSize: 2})
	if len(hits) != 0 {
		t.Fatalf("Lookup() = %v, want no hits", hits)
	}
	if gets := cache.getCalls(); len(gets) != 0 {
		t.Fatalf("cache gets = %d, want 0", len(gets))
	}
}

func testLookupSingleFetch(t *testing.T) {
	keys := []string{"a", "b", "c"}
	cache := &recordingCache{getFn: func(_ context.Context, got []string, _ int) map[int][]float32 {
		if !slices.Equal(got, keys) {
			t.Fatalf("cache keys = %v, want %v", got, keys)
		}
		return map[int][]float32{0: {1}, 2: {5, 6}}
	}}
	hits := Lookup(context.Background(), cache, keys, LookupPolicy{Dim: 512})
	gets := cache.getCalls()
	if len(gets) != 1 {
		t.Fatalf("cache gets = %d, want 1", len(gets))
	}
	if gets[0].dim != 512 {
		t.Fatalf("cache dim = %d, want 512", gets[0].dim)
	}
	if !slices.Equal(gets[0].keys, keys) {
		t.Fatalf("cache keys = %v, want %v", gets[0].keys, keys)
	}
	if len(hits) != 2 || !slices.Equal(hits[0], []float32{1}) || !slices.Equal(hits[2], []float32{5, 6}) {
		t.Fatalf("Lookup() = %v, want slots 0 and 2", hits)
	}
}

func testLookupPagesInOrderFilterHits(t *testing.T) {
	keys := []string{"a", "b", "c", "d", "e"}
	pages := map[string]map[int][]float32{
		"a": {0: {10}, 1: {11, 1}},
		"c": {0: {22, 2}, 1: {33}},
		"e": {0: {44, 4}},
	}
	cache := &recordingCache{getFn: func(_ context.Context, page []string, _ int) map[int][]float32 {
		return pages[page[0]]
	}}
	hits := Lookup(context.Background(), cache, keys, LookupPolicy{
		Dim:      512,
		PageSize: 2,
		HitValid: func(vector []float32) bool { return len(vector) == 2 },
	})
	gets := cache.getCalls()
	if len(gets) != 3 {
		t.Fatalf("cache gets = %d, want 3", len(gets))
	}
	wantKeys := [][]string{{"a", "b"}, {"c", "d"}, {"e"}}
	gotKeys := [][]string{gets[0].keys, gets[1].keys, gets[2].keys}
	if !equalTextGroups(gotKeys, wantKeys) {
		t.Fatalf("page keys = %v, want %v", gotKeys, wantKeys)
	}
	for i, get := range gets {
		if get.dim != 512 {
			t.Fatalf("get %d dim = %d, want 512", i, get.dim)
		}
	}
	want := map[int][]float32{1: {11, 1}, 2: {22, 2}, 4: {44, 4}}
	if len(hits) != len(want) {
		t.Fatalf("Lookup() = %v, want %v", hits, want)
	}
	for idx, vector := range want {
		got, ok := hits[idx]
		if !ok || !slices.Equal(got, vector) {
			t.Fatalf("hit[%d] = %v (present=%v), want %v", idx, got, ok, vector)
		}
	}
}

func TestRunHookOrder(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two", "three", "four"}
	markers := map[string][]float32{"one": {1}, "two": {2}, "three": {3}, "four": {4}}
	var events []string
	embedder := &recordingEmbedder{fn: func(_ context.Context, _ int, chunkTexts []string) ([][]float32, error) {
		events = append(events, "embed")
		return markerVectors(chunkTexts, markers), nil
	}}
	cache := &recordingCache{}
	cache.setFn = func(context.Context, []string, int, [][]float32) {
		events = append(events, "setmany")
	}
	var resolvedSetCounts []int
	var resolved []Chunk
	got, err := Run(ctx, embedder, cache, texts, Policy{
		Order:         Insertion,
		ChunkSize:     2,
		ChunkFallback: 2,
		Gate: func(context.Context) error {
			events = append(events, "gate")
			return nil
		},
		ChunkNeeded: func([]int) bool {
			events = append(events, "needed")
			return true
		},
		Validate: func(Chunk) error {
			events = append(events, "validate")
			return nil
		},
		OnChunkEmbedded: func(Chunk) {
			events = append(events, "embedded")
		},
		Checkpoint: func(Chunk) error {
			events = append(events, "checkpoint")
			return nil
		},
		OnChunkResolved: func(chunk Chunk) {
			events = append(events, "resolved")
			resolvedSetCounts = append(resolvedSetCounts, len(cache.setCalls()))
			resolved = append(resolved, cloneChunk(chunk))
		},
		OnChunkError: func(Chunk, error) bool {
			events = append(events, "error")
			return true
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	assertHookEvents(t, events)
	wantCalls := [][]string{{"one", "two"}, {"three", "four"}}
	assertEmbedCalls(t, embedder, wantCalls)
	assertHookSets(t, cache)
	assertHookResolved(t, resolved, resolvedSetCounts, wantCalls)
	wantVectors := [][]float32{{1}, {2}, {3}, {4}}
	assertRunVectors(t, got, wantVectors)
}

func assertHookEvents(t *testing.T, events []string) {
	wantEvents := []string{
		"gate", "needed", "embed", "validate", "embedded", "checkpoint", "setmany", "resolved",
		"gate", "needed", "embed", "validate", "embedded", "checkpoint", "setmany", "resolved",
	}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("hook events = %v, want %v", events, wantEvents)
	}
}

func assertEmbedCalls(t *testing.T, embedder *recordingEmbedder, wantCalls [][]string) {
	if calls := embedder.callTexts(); !equalTextGroups(calls, wantCalls) {
		t.Fatalf("embed calls = %v, want %v", calls, wantCalls)
	}
}

func assertHookSets(t *testing.T, cache *recordingCache) {
	sets := cache.setCalls()
	if len(sets) != 2 {
		t.Fatalf("cache sets = %d, want 2", len(sets))
	}
	wantSetKeys := [][]string{{"one", "two"}, {"three", "four"}}
	wantSetVectors := [][][]float32{{{1}, {2}}, {{3}, {4}}}
	for i, set := range sets {
		if !slices.Equal(set.keys, wantSetKeys[i]) || set.dim != CanonicalDim || !equalVectors(set.vectors, wantSetVectors[i]) {
			t.Fatalf("set %d = %+v, want keys %v dim %d vectors %v", i, set, wantSetKeys[i], CanonicalDim, wantSetVectors[i])
		}
	}
}

func assertHookResolved(t *testing.T, resolved []Chunk, resolvedSetCounts []int, wantCalls [][]string) {
	if !slices.Equal(resolvedSetCounts, []int{1, 2}) {
		t.Fatalf("resolved set counts = %v, want [1 2]", resolvedSetCounts)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved chunks = %d, want 2", len(resolved))
	}
	wantResolvedIndices := [][]int{{0, 1}, {2, 3}}
	gotResolvedIndices := [][]int{resolved[0].Indices, resolved[1].Indices}
	if !equalIntGroups(gotResolvedIndices, wantResolvedIndices) {
		t.Fatalf("resolved indices = %v, want %v", gotResolvedIndices, wantResolvedIndices)
	}
	if !equalTextGroups([][]string{resolved[0].Texts, resolved[1].Texts}, wantCalls) {
		t.Fatalf("resolved texts = %v, want %v", [][]string{resolved[0].Texts, resolved[1].Texts}, wantCalls)
	}
	wantSetVectors := [][][]float32{{{1}, {2}}, {{3}, {4}}}
	if !equalVectors(resolved[0].Vectors, wantSetVectors[0]) || !equalVectors(resolved[1].Vectors, wantSetVectors[1]) {
		t.Fatalf("resolved vectors = %v, want %v", resolved[0].Vectors, wantSetVectors)
	}
}

func assertRunVectors(t *testing.T, got, want [][]float32) {
	if !equalVectors(got, want) {
		t.Fatalf("Run() vectors = %v, want %v", got, want)
	}
}

func TestRunGatesAndSkips(t *testing.T) {
	t.Run("gate error stops before chunk hooks", testRunGateErrorStopsBeforeHooks)
	t.Run("skips a not-needed chunk and embeds the next", testRunChunkNeededSkipsChunk)
}

func testRunGateErrorStopsBeforeHooks(t *testing.T) {
	ctx := context.Background()
	gateErr := errors.New("gate stopped")
	var events []string
	embedder := &recordingEmbedder{fn: func(_ context.Context, _ int, chunkTexts []string) ([][]float32, error) {
		events = append(events, "embed")
		return markerVectors(chunkTexts, map[string][]float32{"a": {1}, "b": {2}}), nil
	}}
	cache := &recordingCache{}
	cache.setFn = func(context.Context, []string, int, [][]float32) {
		events = append(events, "setmany")
	}
	got, err := Run(ctx, embedder, cache, []string{"a", "b"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Gate: func(context.Context) error {
			events = append(events, "gate")
			return gateErr
		},
		ChunkNeeded: func([]int) bool {
			events = append(events, "needed")
			return true
		},
		Validate: func(Chunk) error {
			events = append(events, "validate")
			return nil
		},
		OnChunkEmbedded: func(Chunk) {
			events = append(events, "embedded")
		},
		Checkpoint: func(Chunk) error {
			events = append(events, "checkpoint")
			return nil
		},
		OnChunkResolved: func(Chunk) {
			events = append(events, "resolved")
		},
		OnChunkError: func(Chunk, error) bool {
			events = append(events, "error")
			return true
		},
	})
	if !errors.Is(err, gateErr) {
		t.Fatalf("Run() error = %v, want %v", err, gateErr)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if !slices.Equal(events, []string{"gate"}) {
		t.Fatalf("events = %v, want [gate]", events)
	}
	if calls := embedder.callTexts(); len(calls) != 0 {
		t.Fatalf("embed calls = %d, want 0", len(calls))
	}
	if sets := cache.setCalls(); len(sets) != 0 {
		t.Fatalf("cache sets = %d, want 0", len(sets))
	}
}

func testRunChunkNeededSkipsChunk(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two"}
	markers := map[string][]float32{"one": {1}, "two": {2}}
	var events []string
	embedder := &recordingEmbedder{fn: func(_ context.Context, _ int, chunkTexts []string) ([][]float32, error) {
		events = append(events, "embed")
		return markerVectors(chunkTexts, markers), nil
	}}
	cache := &recordingCache{}
	cache.setFn = func(context.Context, []string, int, [][]float32) {
		events = append(events, "setmany")
	}
	var resolved []Chunk
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Gate: func(context.Context) error {
			events = append(events, "gate")
			return nil
		},
		ChunkNeeded: func(indices []int) bool {
			events = append(events, "needed")
			return indices[0] != 0
		},
		Validate: func(Chunk) error {
			events = append(events, "validate")
			return nil
		},
		OnChunkEmbedded: func(Chunk) {
			events = append(events, "embedded")
		},
		Checkpoint: func(Chunk) error {
			events = append(events, "checkpoint")
			return nil
		},
		OnChunkResolved: func(chunk Chunk) {
			events = append(events, "resolved")
			resolved = append(resolved, cloneChunk(chunk))
		},
		OnChunkError: func(Chunk, error) bool {
			events = append(events, "error")
			return true
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	wantEvents := []string{"gate", "needed", "gate", "needed", "embed", "validate", "embedded", "checkpoint", "setmany", "resolved"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	if len(got) != 2 || got[0] != nil || !slices.Equal(got[1], []float32{2}) {
		t.Fatalf("Run() vectors = %v, want [<nil> [2]]", got)
	}
	if calls := embedder.callTexts(); !equalTextGroups(calls, [][]string{{"two"}}) {
		t.Fatalf("embed calls = %v, want [[two]]", calls)
	}
	assertSkippedChunkWrites(t, cache, resolved)
}

func assertSkippedChunkWrites(t *testing.T, cache *recordingCache, resolved []Chunk) {
	sets := cache.setCalls()
	if len(sets) != 1 || !slices.Equal(sets[0].keys, []string{"two"}) || sets[0].dim != CanonicalDim || !equalVectors(sets[0].vectors, [][]float32{{2}}) {
		t.Fatalf("cache sets = %+v, want one set of [two] at %d", sets, CanonicalDim)
	}
	if len(resolved) != 1 || !slices.Equal(resolved[0].Indices, []int{1}) || !slices.Equal(resolved[0].Texts, []string{"two"}) {
		t.Fatalf("resolved chunks = %+v, want only chunk [two]", resolved)
	}
}

func TestRunValidationFailure(t *testing.T) {
	ctx := context.Background()
	texts := []string{"a", "b"}
	markers := map[string][]float32{"a": {1}, "b": {2}}
	validateErr := errors.New("validation rejected")
	var events []string
	embedder := &recordingEmbedder{fn: func(_ context.Context, _ int, chunkTexts []string) ([][]float32, error) {
		events = append(events, "embed")
		return markerVectors(chunkTexts, markers), nil
	}}
	cache := &recordingCache{}
	cache.setFn = func(context.Context, []string, int, [][]float32) {
		events = append(events, "setmany")
	}
	var callbackChunk Chunk
	var callbackErr error
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:     2,
		ChunkFallback: 2,
		Validate: func(Chunk) error {
			events = append(events, "validate")
			return validateErr
		},
		OnChunkEmbedded: func(Chunk) {
			events = append(events, "embedded")
		},
		Checkpoint: func(Chunk) error {
			events = append(events, "checkpoint")
			return nil
		},
		OnChunkResolved: func(Chunk) {
			events = append(events, "resolved")
		},
		OnChunkError: func(chunk Chunk, err error) bool {
			events = append(events, "error")
			callbackChunk = cloneChunk(chunk)
			callbackErr = err
			return true
		},
	})
	if !errors.Is(err, validateErr) {
		t.Fatalf("Run() error = %v, want %v", err, validateErr)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	wantEvents := []string{"embed", "validate", "error"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	if !errors.Is(callbackErr, validateErr) {
		t.Fatalf("OnChunkError error = %v, want %v", callbackErr, validateErr)
	}
	if !slices.Equal(callbackChunk.Indices, []int{0, 1}) || !slices.Equal(callbackChunk.Texts, texts) {
		t.Fatalf("OnChunkError chunk = %+v, want indices [0 1] texts %v", callbackChunk, texts)
	}
	if !equalVectors(callbackChunk.Vectors, [][]float32{{1}, {2}}) {
		t.Fatalf("OnChunkError chunk vectors = %v, want [[1] [2]]", callbackChunk.Vectors)
	}
	if sets := cache.setCalls(); len(sets) != 0 {
		t.Fatalf("cache sets = %d, want 0", len(sets))
	}
}

func TestRunCheckpointFailure(t *testing.T) {
	ctx := context.Background()
	texts := []string{"a", "b"}
	markers := map[string][]float32{"a": {1}, "b": {2}}
	checkpointErr := errors.New("checkpoint failed")
	var events []string
	embedder := &recordingEmbedder{fn: func(_ context.Context, _ int, chunkTexts []string) ([][]float32, error) {
		events = append(events, "embed")
		return markerVectors(chunkTexts, markers), nil
	}}
	cache := &recordingCache{}
	cache.setFn = func(context.Context, []string, int, [][]float32) {
		events = append(events, "setmany")
	}
	var callbackChunk Chunk
	var callbackErr error
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:     2,
		ChunkFallback: 2,
		Validate: func(Chunk) error {
			events = append(events, "validate")
			return nil
		},
		OnChunkEmbedded: func(Chunk) {
			events = append(events, "embedded")
		},
		Checkpoint: func(Chunk) error {
			events = append(events, "checkpoint")
			return checkpointErr
		},
		OnChunkResolved: func(Chunk) {
			events = append(events, "resolved")
		},
		OnChunkError: func(chunk Chunk, err error) bool {
			events = append(events, "error")
			callbackChunk = cloneChunk(chunk)
			callbackErr = err
			return true
		},
	})
	if !errors.Is(err, checkpointErr) {
		t.Fatalf("Run() error = %v, want %v", err, checkpointErr)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	wantEvents := []string{"embed", "validate", "embedded", "checkpoint", "error"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	if !errors.Is(callbackErr, checkpointErr) {
		t.Fatalf("OnChunkError error = %v, want %v", callbackErr, checkpointErr)
	}
	if !slices.Equal(callbackChunk.Indices, []int{0, 1}) || !slices.Equal(callbackChunk.Texts, texts) || !equalVectors(callbackChunk.Vectors, [][]float32{{1}, {2}}) {
		t.Fatalf("OnChunkError chunk = %+v, want [a b] with vectors [[1] [2]]", callbackChunk)
	}
	if sets := cache.setCalls(); len(sets) != 0 {
		t.Fatalf("cache sets = %d, want 0", len(sets))
	}
}

func TestRunErrorCallbackContinues(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two"}
	markers := map[string][]float32{"one": {1}, "two": {2}}
	embedErr := errors.New("embed failed")
	var events []string
	embedder := &recordingEmbedder{fn: func(_ context.Context, call int, chunkTexts []string) ([][]float32, error) {
		events = append(events, "embed")
		if call == 0 {
			return nil, embedErr
		}
		return markerVectors(chunkTexts, markers), nil
	}}
	cache := &recordingCache{}
	cache.setFn = func(context.Context, []string, int, [][]float32) {
		events = append(events, "setmany")
	}
	var errorChunk Chunk
	var callbackErr error
	errorCalls := 0
	var resolved []Chunk
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Validate: func(Chunk) error {
			events = append(events, "validate")
			return nil
		},
		OnChunkEmbedded: func(Chunk) {
			events = append(events, "embedded")
		},
		Checkpoint: func(Chunk) error {
			events = append(events, "checkpoint")
			return nil
		},
		OnChunkResolved: func(chunk Chunk) {
			events = append(events, "resolved")
			resolved = append(resolved, cloneChunk(chunk))
		},
		OnChunkError: func(chunk Chunk, err error) bool {
			events = append(events, "error")
			errorCalls++
			errorChunk = cloneChunk(chunk)
			callbackErr = err
			return false
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v, want nil", err)
	}
	assertContinueEventsAndVectors(t, got, events)
	assertContinueErrorAndChunk(t, errorCalls, callbackErr, errorChunk, embedErr)
	assertContinueCacheAndResolved(t, cache, resolved)
}

func assertContinueEventsAndVectors(t *testing.T, got [][]float32, events []string) {
	if len(got) != 2 || got[0] != nil || !slices.Equal(got[1], []float32{2}) {
		t.Fatalf("Run() vectors = %v, want [<nil> [2]]", got)
	}
	wantEvents := []string{"embed", "error", "embed", "validate", "embedded", "checkpoint", "setmany", "resolved"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
}

func assertContinueErrorAndChunk(t *testing.T, errorCalls int, callbackErr error, errorChunk Chunk, embedErr error) {
	if errorCalls != 1 || !errors.Is(callbackErr, embedErr) {
		t.Fatalf("OnChunkError calls = %d, err = %v, want 1 and %v", errorCalls, callbackErr, embedErr)
	}
	if !slices.Equal(errorChunk.Indices, []int{0}) || !slices.Equal(errorChunk.Texts, []string{"one"}) {
		t.Fatalf("OnChunkError chunk = %+v, want indices [0] texts [one]", errorChunk)
	}
	if errorChunk.Vectors != nil || errorChunk.Elapsed != 0 {
		t.Fatalf("OnChunkError chunk vectors = %v elapsed = %v, want nil and 0", errorChunk.Vectors, errorChunk.Elapsed)
	}
}

func assertContinueCacheAndResolved(t *testing.T, cache *recordingCache, resolved []Chunk) {
	sets := cache.setCalls()
	if len(sets) != 1 || !slices.Equal(sets[0].keys, []string{"two"}) || sets[0].dim != CanonicalDim || !equalVectors(sets[0].vectors, [][]float32{{2}}) {
		t.Fatalf("cache sets = %+v, want only [two]", sets)
	}
	if len(resolved) != 1 || !slices.Equal(resolved[0].Indices, []int{1}) || !slices.Equal(resolved[0].Texts, []string{"two"}) {
		t.Fatalf("resolved chunks = %+v, want only [two]", resolved)
	}
}

func TestRunErrorCallbackAborts(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two"}
	markers := map[string][]float32{"one": {1}, "two": {2}}
	embedErr := errors.New("embed failed")
	var events []string
	embedder := &recordingEmbedder{fn: func(_ context.Context, call int, chunkTexts []string) ([][]float32, error) {
		events = append(events, "embed")
		if call == 0 {
			return nil, embedErr
		}
		return markerVectors(chunkTexts, markers), nil
	}}
	cache := &recordingCache{}
	cache.setFn = func(context.Context, []string, int, [][]float32) {
		events = append(events, "setmany")
	}
	var errorChunk Chunk
	var callbackErr error
	errorCalls := 0
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Validate: func(Chunk) error {
			events = append(events, "validate")
			return nil
		},
		OnChunkResolved: func(Chunk) {
			events = append(events, "resolved")
		},
		OnChunkError: func(chunk Chunk, err error) bool {
			events = append(events, "error")
			errorCalls++
			errorChunk = cloneChunk(chunk)
			callbackErr = err
			return true
		},
	})
	if !errors.Is(err, embedErr) {
		t.Fatalf("Run() error = %v, want %v", err, embedErr)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if !slices.Equal(events, []string{"embed", "error"}) {
		t.Fatalf("events = %v, want [embed error]", events)
	}
	if calls := embedder.callTexts(); len(calls) != 1 {
		t.Fatalf("embed calls = %d, want 1", len(calls))
	}
	if errorCalls != 1 || !errors.Is(callbackErr, embedErr) {
		t.Fatalf("OnChunkError calls = %d, err = %v, want 1 and %v", errorCalls, callbackErr, embedErr)
	}
	if !slices.Equal(errorChunk.Indices, []int{0}) || !slices.Equal(errorChunk.Texts, []string{"one"}) || errorChunk.Vectors != nil || errorChunk.Elapsed != 0 {
		t.Fatalf("OnChunkError chunk = %+v, want failed chunk [one] with nil vectors and zero elapsed", errorChunk)
	}
	if sets := cache.setCalls(); len(sets) != 0 {
		t.Fatalf("cache sets = %d, want 0", len(sets))
	}
}

func TestRunErrorCallbackNilAborts(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two"}
	markers := map[string][]float32{"one": {1}, "two": {2}}
	embedErr := errors.New("embed failed")
	var events []string
	embedder := &recordingEmbedder{fn: func(_ context.Context, call int, chunkTexts []string) ([][]float32, error) {
		events = append(events, "embed")
		if call == 0 {
			return nil, embedErr
		}
		return markerVectors(chunkTexts, markers), nil
	}}
	cache := &recordingCache{}
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Validate: func(Chunk) error {
			events = append(events, "validate")
			return nil
		},
		OnChunkResolved: func(Chunk) {
			events = append(events, "resolved")
		},
	})
	if !errors.Is(err, embedErr) {
		t.Fatalf("Run() error = %v, want %v", err, embedErr)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if !slices.Equal(events, []string{"embed"}) {
		t.Fatalf("events = %v, want [embed]", events)
	}
	if calls := embedder.callTexts(); len(calls) != 1 {
		t.Fatalf("embed calls = %d, want 1", len(calls))
	}
	if sets := cache.setCalls(); len(sets) != 0 {
		t.Fatalf("cache sets = %d, want 0", len(sets))
	}
}

func TestRunBackfillPassesAll(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two"}
	vectors := [][]float32{{1, 2, 3}, {4, 5}}
	embedder := &recordingEmbedder{steps: []embedStep{{vectors: vectors}}}
	cache := &recordingCache{}
	var resolved []Chunk
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:             2,
		ChunkFallback:         2,
		BackfillCanonicalOnly: false,
		OnChunkResolved: func(chunk Chunk) {
			resolved = append(resolved, cloneChunk(chunk))
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !equalVectors(got, vectors) {
		t.Fatalf("Run() vectors = %v, want %v", got, vectors)
	}
	sets := cache.setCalls()
	if len(sets) != 1 || !slices.Equal(sets[0].keys, texts) || sets[0].dim != CanonicalDim || !equalVectors(sets[0].vectors, vectors) {
		t.Fatalf("cache sets = %+v, want whole chunk at %d", sets, CanonicalDim)
	}
	if len(resolved) != 1 || !equalVectors(resolved[0].Vectors, vectors) {
		t.Fatalf("resolved chunks = %+v, want chunk with %v", resolved, vectors)
	}
}

func TestRunBackfillFiltersCanonical(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two", "three", "four"}
	v0 := make([]float32, CanonicalDim)
	v0[0] = 1
	v1 := []float32{2, 2, 2}
	v2 := make([]float32, CanonicalDim)
	v2[0] = 3
	v3 := []float32{4, 4, 4, 4, 4}
	vectors := [][]float32{v0, v1, v2, v3}
	embedder := &recordingEmbedder{steps: []embedStep{{vectors: vectors}}}
	cache := &recordingCache{}
	var resolved []Chunk
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:             4,
		ChunkFallback:         4,
		BackfillCanonicalOnly: true,
		OnChunkResolved: func(chunk Chunk) {
			resolved = append(resolved, cloneChunk(chunk))
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !equalVectors(got, vectors) {
		t.Fatalf("Run() vectors = %v, want %v", got, vectors)
	}
	sets := cache.setCalls()
	wantKeys := []string{"one", "three"}
	wantVectors := [][]float32{v0, v2}
	if len(sets) != 1 || !slices.Equal(sets[0].keys, wantKeys) || sets[0].dim != CanonicalDim || !equalVectors(sets[0].vectors, wantVectors) {
		t.Fatalf("cache sets = %+v, want keys %v at %d vectors %v", sets, wantKeys, CanonicalDim, wantVectors)
	}
	if len(resolved) != 1 || !slices.Equal(resolved[0].Texts, texts) || !equalVectors(resolved[0].Vectors, vectors) {
		t.Fatalf("resolved chunks = %+v, want whole chunk", resolved)
	}
}

func TestRunBackfillSkipsWhenNoneQualify(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two"}
	vectors := [][]float32{{1, 2, 3}, {4, 5}}
	embedder := &recordingEmbedder{steps: []embedStep{{vectors: vectors}}}
	cache := &recordingCache{}
	var resolved []Chunk
	got, err := Run(ctx, embedder, cache, texts, Policy{
		ChunkSize:             2,
		ChunkFallback:         2,
		BackfillCanonicalOnly: true,
		OnChunkResolved: func(chunk Chunk) {
			resolved = append(resolved, cloneChunk(chunk))
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !equalVectors(got, vectors) {
		t.Fatalf("Run() vectors = %v, want %v", got, vectors)
	}
	if sets := cache.setCalls(); len(sets) != 0 {
		t.Fatalf("cache sets = %d, want 0", len(sets))
	}
	if len(resolved) != 1 || !slices.Equal(resolved[0].Texts, texts) || !equalVectors(resolved[0].Vectors, vectors) {
		t.Fatalf("resolved chunks = %+v, want chunk with texts %v", resolved, texts)
	}
}

func TestRunDefaultWaitStopsOnDone(t *testing.T) {
	embedErr := errors.New("embed failed")
	ctx := newDoneCanceledContext(context.Background())
	embedder := &recordingEmbedder{steps: []embedStep{{err: embedErr}}}
	got, err := Run(ctx, embedder, &recordingCache{}, []string{"x"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Retry: Retry{
			MaxRetries: 2,
			BaseDelay:  time.Hour,
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if calls := embedder.callTexts(); len(calls) != 1 {
		t.Fatalf("embed calls = %d, want 1", len(calls))
	}
}

func TestRunDefaultWaitCanceled(t *testing.T) {
	embedErr := errors.New("embed failed")
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	embedder := &recordingEmbedder{steps: []embedStep{{err: embedErr}}}
	got, err := Run(canceledCtx, embedder, &recordingCache{}, []string{"x"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Retry: Retry{
			MaxRetries: 2,
			BaseDelay:  time.Hour,
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if calls := embedder.callTexts(); len(calls) != 1 {
		t.Fatalf("embed calls = %d, want 1", len(calls))
	}
}

func TestRunRetryContextError(t *testing.T) {
	ctx := context.Background()
	embedErr := errors.New("embed failed")
	retryCtx, cancel := context.WithCancel(context.Background())
	cancel()
	waitCalls := 0
	embedder := &recordingEmbedder{steps: []embedStep{{err: embedErr}}}
	got, err := Run(ctx, embedder, &recordingCache{}, []string{"x"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Retry: Retry{
			MaxRetries: 2,
			BaseDelay:  time.Hour,
			Ctx:        retryCtx,
			Wait: func(context.Context, time.Duration) error {
				waitCalls++
				return nil
			},
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if calls := embedder.callTexts(); len(calls) != 1 {
		t.Fatalf("embed calls = %d, want 1", len(calls))
	}
	if waitCalls != 0 {
		t.Fatalf("wait calls = %d, want 0", waitCalls)
	}
}

func TestRunRetryWaitError(t *testing.T) {
	ctx := context.Background()
	embedErr := errors.New("embed failed")
	waitErr := context.DeadlineExceeded
	baseDelay := 5 * time.Millisecond
	var delays []time.Duration
	embedder := &recordingEmbedder{steps: []embedStep{{err: embedErr}}}
	got, err := Run(ctx, embedder, &recordingCache{}, []string{"x"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Retry: Retry{
			MaxRetries: 2,
			BaseDelay:  baseDelay,
			Wait: func(_ context.Context, delay time.Duration) error {
				delays = append(delays, delay)
				return waitErr
			},
		},
	})
	if !errors.Is(err, waitErr) {
		t.Fatalf("Run() error = %v, want %v", err, waitErr)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if calls := embedder.callTexts(); len(calls) != 1 {
		t.Fatalf("embed calls = %d, want 1", len(calls))
	}
	if !slices.Equal(delays, []time.Duration{baseDelay}) {
		t.Fatalf("wait delays = %v, want [%v]", delays, baseDelay)
	}
}

func TestRunRetryJitterBounds(t *testing.T) {
	ctx := context.Background()
	errFirst := errors.New("first failure")
	errSecond := errors.New("second failure")
	success := [][]float32{{9}}
	baseDelay := 10 * time.Millisecond
	jitter := 5 * time.Millisecond
	var delays []time.Duration
	embedder := &recordingEmbedder{steps: []embedStep{{err: errFirst}, {err: errSecond}, {vectors: success}}}
	got, err := Run(ctx, embedder, &recordingCache{}, []string{"x"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Retry: Retry{
			MaxRetries: 2,
			BaseDelay:  baseDelay,
			Jitter:     jitter,
			Wait: func(_ context.Context, delay time.Duration) error {
				delays = append(delays, delay)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !equalVectors(got, success) {
		t.Fatalf("Run() vectors = %v, want %v", got, success)
	}
	if len(delays) != 2 {
		t.Fatalf("wait calls = %d, want 2", len(delays))
	}
	if delays[0] < baseDelay || delays[0] >= baseDelay+jitter {
		t.Fatalf("first delay = %v, want in [%v, %v)", delays[0], baseDelay, baseDelay+jitter)
	}
	secondBase := 2 * baseDelay
	if delays[1] < secondBase || delays[1] >= secondBase+jitter {
		t.Fatalf("second delay = %v, want in [%v, %v)", delays[1], secondBase, secondBase+jitter)
	}
}

func TestRunRetryExhausted(t *testing.T) {
	ctx := context.Background()
	errZero := errors.New("failure zero")
	errOne := errors.New("failure one")
	errTwo := errors.New("failure two")
	baseDelay := 10 * time.Millisecond
	var delays []time.Duration
	embedder := &recordingEmbedder{steps: []embedStep{{err: errZero}, {err: errOne}, {err: errTwo}}}
	got, err := Run(ctx, embedder, &recordingCache{}, []string{"x"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Retry: Retry{
			MaxRetries: 2,
			BaseDelay:  baseDelay,
			Wait: func(_ context.Context, delay time.Duration) error {
				delays = append(delays, delay)
				return nil
			},
		},
	})
	if !errors.Is(err, errTwo) {
		t.Fatalf("Run() error = %v, want %v", err, errTwo)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if calls := embedder.callTexts(); len(calls) != 3 {
		t.Fatalf("embed calls = %d, want 3", len(calls))
	}
	wantDelays := []time.Duration{baseDelay, 2 * baseDelay}
	if !slices.Equal(delays, wantDelays) {
		t.Fatalf("wait delays = %v, want %v", delays, wantDelays)
	}
}

func TestRunRetrySuccessDelays(t *testing.T) {
	ctx := context.Background()
	errFirst := errors.New("first failure")
	errSecond := errors.New("second failure")
	success := [][]float32{{7}}
	baseDelay := 10 * time.Millisecond
	var delays []time.Duration
	embedder := &recordingEmbedder{steps: []embedStep{
		{err: errFirst},
		{err: errSecond},
		{vectors: success},
	}}
	got, err := Run(ctx, embedder, &recordingCache{}, []string{"x"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Retry: Retry{
			MaxRetries: 2,
			BaseDelay:  baseDelay,
			Wait: func(_ context.Context, delay time.Duration) error {
				delays = append(delays, delay)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !equalVectors(got, success) {
		t.Fatalf("Run() vectors = %v, want %v", got, success)
	}
	wantCalls := [][]string{{"x"}, {"x"}, {"x"}}
	if calls := embedder.callTexts(); !equalTextGroups(calls, wantCalls) {
		t.Fatalf("embed calls = %v, want %v", calls, wantCalls)
	}
	wantDelays := []time.Duration{baseDelay, 2 * baseDelay}
	if !slices.Equal(delays, wantDelays) {
		t.Fatalf("wait delays = %v, want %v", delays, wantDelays)
	}
}

func TestRunRetryZero(t *testing.T) {
	ctx := context.Background()
	embedErr := errors.New("embed failed")
	waitCalls := 0
	embedder := &recordingEmbedder{steps: []embedStep{{err: embedErr}}}
	got, err := Run(ctx, embedder, &recordingCache{}, []string{"x"}, Policy{
		ChunkSize:     1,
		ChunkFallback: 1,
		Retry: Retry{
			MaxRetries: 0,
			BaseDelay:  time.Hour,
			Wait: func(context.Context, time.Duration) error {
				waitCalls++
				return nil
			},
		},
	})
	if !errors.Is(err, embedErr) {
		t.Fatalf("Run() error = %v, want %v", err, embedErr)
	}
	if got != nil {
		t.Fatalf("Run() vectors = %v, want nil", got)
	}
	if calls := embedder.callTexts(); len(calls) != 1 {
		t.Fatalf("embed calls = %d, want 1", len(calls))
	}
	if waitCalls != 0 {
		t.Fatalf("wait calls = %d, want 0", waitCalls)
	}
}

func TestRunBackfillNilCacheResolves(t *testing.T) {
	ctx := context.Background()
	texts := []string{"one", "two"}
	vectors := [][]float32{{1, 2, 3}, {4, 5}}
	embedder := &recordingEmbedder{steps: []embedStep{{vectors: vectors}}}
	var resolved []Chunk
	got, err := Run(ctx, embedder, nil, texts, Policy{
		ChunkSize:     2,
		ChunkFallback: 2,
		OnChunkResolved: func(chunk Chunk) {
			resolved = append(resolved, cloneChunk(chunk))
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !equalVectors(got, vectors) {
		t.Fatalf("Run() vectors = %v, want %v", got, vectors)
	}
	if len(resolved) != 1 || !slices.Equal(resolved[0].Texts, texts) || !equalVectors(resolved[0].Vectors, vectors) {
		t.Fatalf("resolved chunks = %+v, want chunk with texts %v", resolved, texts)
	}
}
