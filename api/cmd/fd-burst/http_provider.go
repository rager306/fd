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

func clampInt(v, hi int) int {
	if v < 1 {
		return 1
	}
	if v > hi {
		return hi
	}
	return v
}

func (p *httpVectorProvider) EmbedRecords(ctx context.Context, records []missRecord, chunkSize, concurrency int) ([]ingestRecord, error) {
	if len(records) == 0 {
		return nil, nil
	}
	chunkSize = clampInt(chunkSize, 64)
	concurrency = max(concurrency, 1)
	chunks := make([][]missRecord, 0, (len(records)+chunkSize-1)/chunkSize)
	for start := 0; start < len(records); start += chunkSize {
		end := min(start+chunkSize, len(records))
		chunks = append(chunks, records[start:end])
	}
	results := make([][]ingestRecord, len(chunks))
	workers := min(concurrency, len(chunks))
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var next atomic.Int64
	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(chunks) || workerCtx.Err() != nil {
					return
				}
				chunk := chunks[idx]
				texts := make([]string, len(chunk))
				for i, rec := range chunk {
					texts[i] = rec.Text
				}
				embeddings, err := p.embedChunk(workerCtx, texts)
				if err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
				if len(embeddings) != len(chunk) {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("provider returned %d embeddings for %d texts", len(embeddings), len(chunk))
						cancel()
					})
					return
				}
				out := make([]ingestRecord, len(chunk))
				for i, rec := range chunk {
					recType := rec.Type
					if recType == "" {
						recType = recordMiss
					}
					out[i] = ingestRecord{Type: recType, Digest: rec.Digest, Embedding: embeddings[i]}
				}
				results[idx] = out
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]ingestRecord, 0, len(records))
	for _, part := range results {
		out = append(out, part...)
	}
	return out, nil
}

func (p *httpVectorProvider) embedChunk(ctx context.Context, texts []string) ([]string, error) {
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
			embeddings, err = decodeTEIEmbeddings(raw, len(texts))
		default:
			embeddings, err = decodeOpenAIEmbeddings(raw, len(texts))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return embeddings, nil
}

func (p *httpVectorProvider) buildEmbedRequest(texts []string) (requestBody []byte, endpoint string, err error) {
	if p.teiAPI == teiAPINative {
		payload := struct {
			Inputs    []string `json:"inputs"`
			Normalize bool     `json:"normalize"`
			Truncate  bool     `json:"truncate"`
		}{Inputs: texts, Normalize: true, Truncate: true}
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
	}{Input: texts, EncodingFormat: "base64", Model: p.modelID}
	requestBody, err = json.Marshal(payload)
	if err != nil {
		return nil, "", fmt.Errorf("encode OpenAI request: %w", err)
	}
	return requestBody, p.baseURL + "/v1/embeddings", nil
}

func decodeTEIEmbeddings(raw []byte, expected int) ([]string, error) {
	var vectors [][]float64
	if err := json.Unmarshal(raw, &vectors); err != nil {
		return nil, fmt.Errorf("decode TEI embedding response: %w", err)
	}
	if len(vectors) != expected {
		return nil, fmt.Errorf("TEI /embed returned %d vectors, want %d", len(vectors), expected)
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

func decodeOpenAIEmbeddings(raw []byte, expected int) ([]string, error) {
	var parsed struct {
		Data []struct {
			Index     *int            `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode OpenAI embedding response: %w", err)
	}
	if len(parsed.Data) != expected {
		return nil, fmt.Errorf("OpenAI /v1/embeddings returned %d items, want %d", len(parsed.Data), expected)
	}
	ordered := make([]json.RawMessage, expected)
	for _, item := range parsed.Data {
		if item.Index == nil {
			return nil, fmt.Errorf("OpenAI /v1/embeddings returned an item with missing or invalid index")
		}
		idx := *item.Index
		if idx < 0 || idx >= expected {
			return nil, fmt.Errorf("OpenAI /v1/embeddings returned out-of-range index %d", idx)
		}
		if ordered[idx] != nil {
			return nil, fmt.Errorf("OpenAI /v1/embeddings returned duplicate index %d", idx)
		}
		ordered[idx] = item.Embedding
	}
	out := make([]string, expected)
	for i, rawEmbedding := range ordered {
		if rawEmbedding == nil {
			return nil, fmt.Errorf("OpenAI /v1/embeddings returned non-permutation indexes")
		}
		trimmed := bytes.TrimSpace(rawEmbedding)
		if len(trimmed) == 0 {
			return nil, fmt.Errorf("OpenAI /v1/embeddings item %d has empty embedding", i)
		}
		if trimmed[0] == '"' {
			var encoded string
			if err := json.Unmarshal(trimmed, &encoded); err != nil {
				return nil, fmt.Errorf("OpenAI /v1/embeddings item %d has invalid base64 embedding: %w", i, err)
			}
			out[i] = encoded
			continue
		}
		var vec []float64
		if err := json.Unmarshal(trimmed, &vec); err != nil {
			return nil, fmt.Errorf("OpenAI /v1/embeddings item %d has invalid embedding: %w", i, err)
		}
		encoded, err := encodeFloat32Base64(vec)
		if err != nil {
			return nil, fmt.Errorf("OpenAI /v1/embeddings item %d: %w", i, err)
		}
		out[i] = encoded
	}
	return out, nil
}

func encodeFloat32Base64(vec []float64) (string, error) {
	if len(vec) == 0 {
		return "", fmt.Errorf("empty embedding vector")
	}
	raw := make([]byte, len(vec)*4)
	for i, v := range vec {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "", fmt.Errorf("non-finite float32 at index %d", i)
		}
		binary.LittleEndian.PutUint32(raw[i*4:], math.Float32bits(float32(v)))
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}
