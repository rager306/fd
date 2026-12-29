package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxProviderResponseBytes = 64 << 20

type httpVectorProvider struct {
	baseURL  string
	teiAPI   string
	modelID  string
	apiKey   string
	client   *http.Client
	timeout  time.Duration
	attempts int
}

func newHTTPVectorProvider(cfg config) *httpVectorProvider {
	return &httpVectorProvider{
		baseURL:  strings.TrimRight(cfg.teiURL, "/"),
		teiAPI:   cfg.teiAPI,
		modelID:  cfg.model,
		apiKey:   cfg.teiAPIKey,
		client:   newHTTPClient(),
		timeout:  cfg.timeout,
		attempts: defaultRetryRetries,
	}
}

type chunkOptions struct {
	chunkSize   int
	concurrency int
}

type chunkIndex int

type embeddingCount int

type embeddingIndex int

type embeddingResponse []byte

type embeddingTexts []string

type floatVector []float64

func (p *httpVectorProvider) EmbedRecords(ctx context.Context, records []missRecord, chunkSize, concurrency int) ([]ingestRecord, error) {
	if len(records) == 0 {
		return nil, nil
	}
	options := chunkOptions{
		chunkSize:   clampInt(chunkSize, 64),
		concurrency: max(concurrency, 1),
	}
	runner := p.newChunkRunner(ctx, records, options)
	defer runner.cancel()
	runner.run()
	if runner.firstErr != nil {
		return nil, runner.firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return runner.joinedResults(), nil
}

type httpChunkRunner struct {
	provider  *httpVectorProvider
	chunks    [][]missRecord
	results   [][]ingestRecord
	workerCtx context.Context
	cancel    context.CancelFunc
	next      atomic.Int64
	firstErr  error
	errOnce   sync.Once
	workers   int
	total     int
}

func (p *httpVectorProvider) newChunkRunner(ctx context.Context, records []missRecord, options chunkOptions) *httpChunkRunner {
	workerCtx, cancel := context.WithCancel(ctx)
	chunks := chunkMissRecords(records, options)
	return &httpChunkRunner{
		provider:  p,
		chunks:    chunks,
		results:   make([][]ingestRecord, len(chunks)),
		workerCtx: workerCtx,
		cancel:    cancel,
		workers:   options.concurrency,
		total:     len(records),
	}
}

func (r *httpChunkRunner) run() {
	var wg sync.WaitGroup
	for range r.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.worker()
		}()
	}
	wg.Wait()
}

func (r *httpChunkRunner) worker() {
	for {
		idx := chunkIndex(r.next.Add(1) - 1)
		if int(idx) >= len(r.chunks) {
			return
		}
		if r.workerCtx.Err() != nil {
			return
		}
		if err := r.process(idx); err != nil {
			r.fail(err)
			return
		}
	}
}

func (r *httpChunkRunner) process(index chunkIndex) error {
	chunk := r.chunks[int(index)]
	embeddings, err := r.provider.embedChunk(r.workerCtx, chunkTexts(chunk))
	if err != nil {
		return err
	}
	if len(embeddings) != len(chunk) {
		return fmt.Errorf("provider returned %d embeddings for %d texts", len(embeddings), len(chunk))
	}
	r.results[int(index)] = chunkIngestRecords(chunk, embeddings)
	return nil
}

func (r *httpChunkRunner) fail(err error) {
	r.errOnce.Do(func() {
		r.firstErr = err
		r.cancel()
	})
}

func chunkMissRecords(records []missRecord, options chunkOptions) [][]missRecord {
	size := options.chunkSize
	chunks := make([][]missRecord, 0, (len(records)+size-1)/size)
	for start := 0; start < len(records); start += size {
		end := min(start+size, len(records))
		chunks = append(chunks, records[start:end])
	}
	return chunks
}

func chunkTexts(chunk []missRecord) embeddingTexts {
	texts := make(embeddingTexts, len(chunk))
	for i := range chunk {
		texts[i] = chunk[i].Text
	}
	return texts
}

func chunkIngestRecords(chunk []missRecord, embeddings embeddingTexts) []ingestRecord {
	out := make([]ingestRecord, len(chunk))
	for i := range chunk {
		recType := chunk[i].Type
		if recType == "" {
			recType = recordMiss
		}
		out[i] = ingestRecord{Type: recType, Digest: chunk[i].Digest, Embedding: embeddings[i]}
	}
	return out
}

func (r *httpChunkRunner) joinedResults() []ingestRecord {
	out := make([]ingestRecord, 0, r.total)
	for _, part := range r.results {
		out = append(out, part...)
	}
	return out
}

func (p *httpVectorProvider) embedChunk(ctx context.Context, texts embeddingTexts) (embeddingTexts, error) {
	body, endpoint, err := p.buildEmbedRequest(texts)
	if err != nil {
		return nil, err
	}
	var embeddings []string
	err = retryOperation(ctx, p.attempts, func() error {
		reqCtx, cancel := requestContext(ctx, p.timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build embedding request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		setBearer(req, p.apiKey)
		resp, err := p.client.Do(req)
		if err != nil {
			return fmt.Errorf("embedding request: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return sanitizedHTTPError("embedding request", resp.StatusCode, readErrorBody(resp))
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderResponseBytes))
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("read embedding response: %w", err)
		}
		switch p.teiAPI {
		case teiAPINative:
			embeddings, err = decodeTEIEmbeddings(embeddingResponse(raw), embeddingCount(len(texts)))
		default:
			embeddings, err = decodeOpenAIEmbeddings(embeddingResponse(raw), embeddingCount(len(texts)))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return embeddings, nil
}

func (p *httpVectorProvider) buildEmbedRequest(texts embeddingTexts) (requestBody []byte, endpoint string, err error) {
	if p.teiAPI == teiAPINative {
		payload := struct {
			Inputs    []string `json:"inputs"`
			Normalize bool     `json:"normalize"`
			Truncate  bool     `json:"truncate"`
		}{Inputs: []string(texts), Normalize: true, Truncate: true}
		requestBody, err = json.Marshal(payload)
		if err != nil {
			return nil, "", fmt.Errorf("encode TEI request: %w", err)
		}
		return requestBody, p.baseURL + "/embed", nil
	}
	payload := struct {
		Input          []string `json:"input"`
		EncodingFormat string   `json:"encoding_format"`
		Model          string   `json:"model,omitempty"`
	}{Input: []string(texts), EncodingFormat: "base64", Model: p.modelID}
	requestBody, err = json.Marshal(payload)
	if err != nil {
		return nil, "", fmt.Errorf("encode OpenAI request: %w", err)
	}
	return requestBody, p.baseURL + "/v1/embeddings", nil
}

func decodeTEIEmbeddings(raw embeddingResponse, expected embeddingCount) ([]string, error) {
	var vectors [][]float64
	if err := json.Unmarshal(raw, &vectors); err != nil {
		return nil, fmt.Errorf("decode TEI embedding response: %w", err)
	}
	if len(vectors) != int(expected) {
		return nil, fmt.Errorf("TEI /embed returned %d vectors, want %d", len(vectors), int(expected))
	}
	out := make([]string, len(vectors))
	for i, vec := range vectors {
		encoded, err := encodeFloat32Base64(vec)
		if err != nil {
			return nil, fmt.Errorf("TEI vector %d: %w", i, err)
		}
		out[i] = encoded
	}
	return out, nil
}

type openAIEmbedding struct {
	Index     *int            `json:"index"`
	Embedding json.RawMessage `json:"embedding"`
}

func decodeOpenAIEmbeddings(raw embeddingResponse, expected embeddingCount) ([]string, error) {
	var parsed struct {
		Data []openAIEmbedding `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode OpenAI embedding response: %w", err)
	}
	if len(parsed.Data) != int(expected) {
		return nil, fmt.Errorf("OpenAI /v1/embeddings returned %d items, want %d", len(parsed.Data), int(expected))
	}
	return orderOpenAIEmbeddings(parsed.Data, expected)
}

func orderOpenAIEmbeddings(items []openAIEmbedding, expected embeddingCount) ([]string, error) {
	ordered := make([]json.RawMessage, int(expected))
	for _, item := range items {
		if err := placeOpenAIItem(ordered, item, expected); err != nil {
			return nil, err
		}
	}
	return decodeOrderedEmbeddings(ordered)
}

func placeOpenAIItem(ordered []json.RawMessage, item openAIEmbedding, expected embeddingCount) error {
	if item.Index == nil {
		return fmt.Errorf("OpenAI /v1/embeddings returned an item with missing or invalid index")
	}
	idx := *item.Index
	if idx < 0 {
		return fmt.Errorf("OpenAI /v1/embeddings returned out-of-range index %d", idx)
	}
	if idx >= int(expected) {
		return fmt.Errorf("OpenAI /v1/embeddings returned out-of-range index %d", idx)
	}
	if ordered[idx] != nil {
		return fmt.Errorf("OpenAI /v1/embeddings returned duplicate index %d", idx)
	}
	ordered[idx] = item.Embedding
	return nil
}

func decodeOrderedEmbeddings(ordered []json.RawMessage) ([]string, error) {
	out := make([]string, len(ordered))
	for i, rawEmbedding := range ordered {
		encoded, err := decodeOpenAIEmbedding(rawEmbedding, embeddingIndex(i))
		if err != nil {
			return nil, err
		}
		out[i] = encoded
	}
	return out, nil
}

func decodeOpenAIEmbedding(rawEmbedding json.RawMessage, index embeddingIndex) (string, error) {
	if rawEmbedding == nil {
		return "", fmt.Errorf("OpenAI /v1/embeddings returned non-permutation indexes")
	}
	trimmed := bytes.TrimSpace(rawEmbedding)
	if len(trimmed) == 0 {
		return "", fmt.Errorf("OpenAI /v1/embeddings item %d has empty embedding", index)
	}
	if trimmed[0] == '"' {
		var encoded string
		if err := json.Unmarshal(trimmed, &encoded); err != nil {
			return "", fmt.Errorf("OpenAI /v1/embeddings item %d has invalid base64 embedding: %w", index, err)
		}
		return encoded, nil
	}
	var vec []float64
	if err := json.Unmarshal(trimmed, &vec); err != nil {
		return "", fmt.Errorf("OpenAI /v1/embeddings item %d has invalid embedding: %w", index, err)
	}
	encoded, err := encodeFloat32Base64(floatVector(vec))
	if err != nil {
		return "", fmt.Errorf("OpenAI /v1/embeddings item %d: %w", index, err)
	}
	return encoded, nil
}

func encodeFloat32Base64(vec floatVector) (string, error) {
	if len(vec) == 0 {
		return "", fmt.Errorf("empty embedding vector")
	}
	raw := make([]byte, len(vec)*4)
	for i, v := range vec {
		if math.IsNaN(v) {
			return "", fmt.Errorf("non-finite float32 at index %d", i)
		}
		if math.IsInf(v, 0) {
			return "", fmt.Errorf("non-finite float32 at index %d", i)
		}
		binary.LittleEndian.PutUint32(raw[i*4:], math.Float32bits(float32(v)))
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}
