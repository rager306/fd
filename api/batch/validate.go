package batch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"fd-api/embed"
)

const (
	maxValidationErrors    = 50
	maxLineInputs          = 128
	maxLineTotalChars      = 1200000
	defaultCPUSecsPerText  = 1.2
	defaultCacheLookupSize = 128
	paramInput             = "input"
	errCodeInputRequired   = "input_required"
)

type rawInputLine struct {
	CustomID string          `json:"custom_id"`
	Method   string          `json:"method"`
	URL      string          `json:"url"`
	Body     json.RawMessage `json:"body"`
}

type rawEmbedBody struct {
	Input          json.RawMessage `json:"input"`
	Dimensions     *int            `json:"dimensions,omitempty"`
	EncodingFormat string          `json:"encoding_format,omitempty"`
}

// ParsedRequest is one validated line from a batch input JSONL file.
type ParsedRequest struct {
	LineNumber     int
	CustomID       string
	Texts          []string
	Digests        []string
	Dims           int
	EncodingFormat string
	PromptTokens   int
}

// ParsedBatch holds all validated lines and their deduplicated unique texts.
type ParsedBatch struct {
	Requests        []ParsedRequest
	UniqueOrder     []string
	UniqueTexts     map[string]string
	TotalTexts      int
	EstimatedTokens int
	// ValidationErrorCount is the total number of validation errors observed,
	// including entries omitted after the 50-item valErrs display cap.
	ValidationErrorCount int
}

// ParseInputFile streams and validates an OpenAI Batch JSONL input file using
// stdlib encoding/json. Validation errors are returned in valErrs (capped at 50)
// without failing on I/O so the caller can mark the batch failed cleanly.
func ParseInputFile(r io.Reader, maxRequests int) (*ParsedBatch, []ItemError, error) {
	if maxRequests <= 0 {
		maxRequests = DefaultMaxRequestsPerBatch
	}
	parsed := &ParsedBatch{
		UniqueTexts: make(map[string]string),
	}
	seenIDs := make(map[string]struct{})
	var valErrs []ItemError
	addErr := func(code, param, msg string, line int) {
		parsed.ValidationErrorCount++
		if len(valErrs) < maxValidationErrors {
			valErrs = append(valErrs, ItemError{
				Code:    code,
				Param:   param,
				Message: msg,
				Line:    line,
			})
		}
	}

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), DefaultMaxLineBytes)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}
		if len(parsed.Requests) >= maxRequests {
			return nil, nil, fmt.Errorf("%w: max %d requests", ErrTooManyRequests, maxRequests)
		}
		req, bErr := parseOneLine(raw, lineNo, seenIDs)
		if bErr != nil {
			addErr(bErr.Code, bErr.Param, bErr.Message, bErr.Line)
			continue
		}
		seenIDs[req.CustomID] = struct{}{}
		parsed.Requests = append(parsed.Requests, req)
		parsed.TotalTexts += len(req.Texts)
		parsed.EstimatedTokens += req.PromptTokens
		for i, dig := range req.Digests {
			if _, exists := parsed.UniqueTexts[dig]; !exists {
				parsed.UniqueTexts[dig] = req.Texts[i]
				parsed.UniqueOrder = append(parsed.UniqueOrder, dig)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, nil, fmt.Errorf("%w: JSONL line exceeds %d bytes", ErrFileTooLarge, DefaultMaxLineBytes)
		}
		return nil, nil, fmt.Errorf("read input jsonl: %w", err)
	}
	if len(parsed.Requests) == 0 && len(valErrs) == 0 {
		addErr("empty_file", "input_file_id", "input file contains no batch requests", 0)
	}
	return parsed, valErrs, nil
}

func parseOneLine(raw string, lineNo int, seenIDs map[string]struct{}) (ParsedRequest, *ItemError) {
	var line rawInputLine
	if err := json.Unmarshal([]byte(raw), &line); err != nil {
		return ParsedRequest{}, &ItemError{Code: "invalid_json", Message: "malformed JSONL record", Line: lineNo}
	}
	cid := strings.TrimSpace(line.CustomID)
	if cid == "" {
		return ParsedRequest{}, &ItemError{Code: "invalid_custom_id", Param: "custom_id", Message: "custom_id is required", Line: lineNo}
	}
	if _, dup := seenIDs[cid]; dup {
		return ParsedRequest{}, &ItemError{Code: "duplicate_custom_id", Param: "custom_id", Message: "duplicate custom_id", Line: lineNo}
	}
	if !strings.EqualFold(strings.TrimSpace(line.Method), http.MethodPost) {
		return ParsedRequest{}, &ItemError{Code: "invalid_method", Param: "method", Message: "method must be POST", Line: lineNo}
	}
	if strings.TrimSpace(line.URL) != EndpointEmbeddings {
		return ParsedRequest{}, &ItemError{Code: "invalid_url", Param: "url", Message: "url must be /v1/embeddings", Line: lineNo}
	}
	return parseLineBody(cid, line.Body, lineNo)
}

func parseLineBody(customID string, rawBody json.RawMessage, lineNo int) (ParsedRequest, *ItemError) {
	var body rawEmbedBody
	if err := json.Unmarshal(rawBody, &body); err != nil {
		return ParsedRequest{}, &ItemError{Code: "invalid_body", Param: "body", Message: "body must be a JSON object", Line: lineNo}
	}
	texts, bErr := parseLineInputs(body.Input, lineNo)
	if bErr != nil {
		return ParsedRequest{}, bErr
	}
	dims := CanonicalDim
	if body.Dimensions != nil {
		if *body.Dimensions != 512 && *body.Dimensions != CanonicalDim {
			return ParsedRequest{}, &ItemError{Code: "dimensions_invalid", Param: "dimensions", Message: "dimensions must be 512 or 1024", Line: lineNo}
		}
		dims = *body.Dimensions
	}
	encFmt := embed.EncodingFormatFloat
	if body.EncodingFormat != "" {
		if body.EncodingFormat != embed.EncodingFormatFloat && body.EncodingFormat != embed.EncodingFormatBase64 {
			return ParsedRequest{}, &ItemError{Code: "encoding_format_invalid", Param: "encoding_format", Message: "encoding_format must be float or base64", Line: lineNo}
		}
		encFmt = body.EncodingFormat
	}

	digests := make([]string, len(texts))
	totalRunes := 0
	for i, text := range texts {
		digests[i] = DigestHex(text)
		totalRunes += utf8.RuneCountInString(text)
	}
	if totalRunes > maxLineTotalChars {
		return ParsedRequest{}, &ItemError{Code: "payload_too_large", Param: paramInput, Message: "total input characters exceed 1200000", Line: lineNo}
	}
	tokens := totalRunes / 4
	if tokens < 1 {
		tokens = 1
	}
	return ParsedRequest{
		LineNumber:     lineNo,
		CustomID:       customID,
		Texts:          texts,
		Digests:        digests,
		Dims:           dims,
		EncodingFormat: encFmt,
		PromptTokens:   tokens,
	}, nil
}

func parseLineInputs(raw json.RawMessage, lineNo int) ([]string, *ItemError) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, &ItemError{Code: errCodeInputRequired, Param: paramInput, Message: "input is required", Line: lineNo}
	}
	var texts []string
	if strings.HasPrefix(trimmed, "\"") {
		var single string
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil, &ItemError{Code: errCodeInputRequired, Param: paramInput, Message: "invalid string input", Line: lineNo}
		}
		texts = []string{single}
	} else {
		if err := json.Unmarshal(raw, &texts); err != nil {
			return nil, &ItemError{Code: errCodeInputRequired, Param: paramInput, Message: "input must be a string or array of strings", Line: lineNo}
		}
	}
	if len(texts) == 0 {
		return nil, &ItemError{Code: errCodeInputRequired, Param: paramInput, Message: "input must be non-empty", Line: lineNo}
	}
	if len(texts) > maxLineInputs {
		return nil, &ItemError{Code: "batch_too_large", Param: paramInput, Message: "input array exceeds 128 items", Line: lineNo}
	}
	for _, t := range texts {
		if strings.TrimSpace(t) == "" {
			return nil, &ItemError{Code: errCodeInputRequired, Param: paramInput, Message: "input items must be non-empty", Line: lineNo}
		}
	}
	return texts, nil
}

type outputRecord struct {
	ID       string          `json:"id"`
	CustomID string          `json:"custom_id"`
	Response *outputResponse `json:"response"`
	Error    *ItemError      `json:"error"`
}

type outputResponse struct {
	StatusCode int                      `json:"status_code"`
	RequestID  string                   `json:"request_id"`
	Body       embed.EmbeddingsResponse `json:"body"`
}

var errMissingVector = errors.New("missing embedding vector during materialization")

type quotaBudget struct {
	limit   int64
	written int64
}

func (q *quotaBudget) add(n int64) error {
	if q == nil || q.limit <= 0 {
		return nil
	}
	if n > max(q.limit-q.written, 0) {
		return fmt.Errorf("%w: materialized output exceeds remaining %d byte quota", ErrStorageQuotaExceeded, q.limit)
	}
	q.written += n
	return nil
}

type quotaCountingWriter struct {
	dst    io.Writer
	budget *quotaBudget
}

func (w *quotaCountingWriter) Write(p []byte) (int, error) {
	if err := w.budget.add(int64(len(p))); err != nil {
		return 0, err
	}
	return w.dst.Write(p)
}

type lazyTempStream struct {
	store     *Store
	batchID   string
	prefix    string
	budget    *quotaBudget
	f         *os.File
	bw        *bufio.Writer
	enc       *json.Encoder
	committed bool
}

func (s *lazyTempStream) write(v any) error {
	if s.f == nil {
		f, err := s.store.TempFile(s.prefix)
		if err != nil {
			return fmt.Errorf("create %s temp file: %w", s.prefix, err)
		}
		s.f = f
		s.bw = bufio.NewWriterSize(f, 64<<10)
		s.enc = json.NewEncoder(&quotaCountingWriter{dst: s.bw, budget: s.budget})
	}
	return s.enc.Encode(v)
}

func (s *lazyTempStream) hasData() bool {
	return s.f != nil
}

func (s *lazyTempStream) commit(name, purpose string, ttl time.Duration) (*FileObject, error) {
	obj, err := finalizeTempFile(s.store, s.batchID, s.f, s.bw, name, purpose, ttl)
	if err != nil {
		return nil, err
	}
	s.committed = true
	return obj, nil
}

func (s *lazyTempStream) cleanup() {
	if s.f != nil && !s.committed {
		path := s.f.Name()
		_ = s.f.Close()
		_ = os.Remove(path)
	}
}

// MaterializeOutputBatched streams OpenAI-compatible output.jsonl (and
// errors.jsonl if any lines failed when strict is false) directly to disk while
// resolving vectors in bounded windows (<=128 unique digests at a time) so peak
// RAM stays O(1) even for 500K-text batches while batching L2 cache lookups.
// When strict is true, any missing vector aborts immediately with errMissingVector
// without committing files so the caller can recover cache evictions safely.
func MaterializeOutputBatched(
	ctx context.Context,
	store *Store,
	batchID string,
	parsed *ParsedBatch,
	resolveMany func(digests []string) map[string][]float32,
	modelID string,
	ttl time.Duration,
	strict bool,
) (outFile, errFile *FileObject, completed, failed int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, 0, err
	}
	budget, err := newMaterializeQuotaBudget(store, batchID)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	outStream := &lazyTempStream{store: store, batchID: batchID, prefix: "batch-out", budget: &budget}
	errStream := &lazyTempStream{store: store, batchID: batchID, prefix: "batch-err", budget: &budget}
	defer outStream.cleanup()
	defer errStream.cleanup()

	for start := 0; start < len(parsed.Requests); {
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, 0, err
		}
		end, windowDigests := nextMaterializeWindow(parsed.Requests, start)
		vecs := resolveMany(windowDigests)
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, 0, err
		}
		resolveOne := func(digest string) ([]float32, bool) {
			v, ok := vecs[digest]
			return v, ok
		}
		for idx := start; idx < end; idx++ {
			if err := ctx.Err(); err != nil {
				return nil, nil, 0, 0, err
			}
			cDelta, fDelta, err := writeMaterializedRequest(batchID, modelID, idx, parsed.Requests[idx], resolveOne, outStream, errStream, strict)
			if err != nil {
				return nil, nil, 0, 0, err
			}
			completed += cDelta
			failed += fDelta
		}
		start = end
	}

	outFile, errFile, err = commitMaterializeStreams(ctx, batchID, ttl, outStream, errStream)
	if err != nil {
		return outFile, nil, completed, failed, err
	}
	return outFile, errFile, completed, failed, nil
}

func newMaterializeQuotaBudget(store *Store, batchID string) (quotaBudget, error) {
	if store.MaxStorageBytes() <= 0 {
		return quotaBudget{}, nil
	}
	rem := store.RemainingStorageForBatch(batchID)
	if rem <= 0 {
		return quotaBudget{}, fmt.Errorf("%w: no remaining quota for materialized output", ErrStorageQuotaExceeded)
	}
	return quotaBudget{limit: rem}, nil
}

func writeMaterializedRequest(
	batchID, modelID string,
	idx int,
	req ParsedRequest,
	resolveOne func(string) ([]float32, bool),
	outStream, errStream *lazyTempStream,
	strict bool,
) (completedDelta, failedDelta int, err error) {
	reqID := fmt.Sprintf("%s_%d", batchID, idx)
	items, ok := buildLineEmbeddingItems(req, resolveOne)
	if !ok {
		if strict {
			return 0, 0, errMissingVector
		}
		rec := outputRecord{
			ID:       "batch_req_" + reqID,
			CustomID: req.CustomID,
			Error: &ItemError{
				Code:    "missing_embedding",
				Message: "embedding could not be computed for one or more inputs",
				Line:    req.LineNumber,
			},
		}
		if err := errStream.write(rec); err != nil {
			return 0, 0, fmt.Errorf("write error record: %w", err)
		}
		return 0, 1, nil
	}
	rec := outputRecord{
		ID:       "batch_req_" + reqID,
		CustomID: req.CustomID,
		Response: &outputResponse{
			StatusCode: http.StatusOK,
			RequestID:  reqID,
			Body: embed.EmbeddingsResponse{
				Object: embed.ObjectList,
				Model:  modelID,
				Data:   items,
				Usage: embed.Usage{
					PromptTokens: req.PromptTokens,
					TotalTokens:  req.PromptTokens,
				},
			},
		},
	}
	if err := outStream.write(rec); err != nil {
		return 0, 0, fmt.Errorf("write output record: %w", err)
	}
	return 1, 0, nil
}

func commitMaterializeStreams(
	ctx context.Context,
	batchID string,
	ttl time.Duration,
	outStream, errStream *lazyTempStream,
) (outFile, errFile *FileObject, err error) {
	if outStream.hasData() {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		outFile, err = outStream.commit(batchID+"_output.jsonl", FilePurposeBatchOutput, ttl)
		if err != nil {
			return nil, nil, err
		}
	}
	if errStream.hasData() {
		if err := ctx.Err(); err != nil {
			return outFile, nil, err
		}
		errFile, err = errStream.commit(batchID+"_errors.jsonl", FilePurposeBatchError, ttl)
		if err != nil {
			return outFile, nil, err
		}
	}
	return outFile, errFile, nil
}

func nextMaterializeWindow(requests []ParsedRequest, start int) (end int, uniqueDigests []string) {
	seen := make(map[string]struct{}, defaultCacheLookupSize)
	uniqueDigests = make([]string, 0, defaultCacheLookupSize)
	end = start
	for end < len(requests) {
		var reqNew []string
		var reqSeen map[string]struct{}
		for _, dig := range requests[end].Digests {
			if _, ok := seen[dig]; ok {
				continue
			}
			if reqSeen == nil {
				reqSeen = make(map[string]struct{}, len(requests[end].Digests))
			}
			if _, dup := reqSeen[dig]; dup {
				continue
			}
			reqSeen[dig] = struct{}{}
			reqNew = append(reqNew, dig)
		}
		if end > start && len(uniqueDigests)+len(reqNew) > defaultCacheLookupSize {
			break
		}
		for _, dig := range reqNew {
			seen[dig] = struct{}{}
			uniqueDigests = append(uniqueDigests, dig)
		}
		end++
	}
	return end, uniqueDigests
}

func buildLineEmbeddingItems(req ParsedRequest, resolve func(string) ([]float32, bool)) ([]embed.EmbeddingObj, bool) {
	items := make([]embed.EmbeddingObj, len(req.Digests))
	for i, dig := range req.Digests {
		vec, ok := resolve(dig)
		if !ok || len(vec) < req.Dims {
			return nil, false
		}
		sliced := vec[:req.Dims]
		var encoded any
		if req.EncodingFormat == embed.EncodingFormatBase64 {
			encoded = embed.EncodeEmbedding(sliced, embed.EncodingFormatBase64)
		} else {
			encoded = sliced
		}
		items[i] = embed.EmbeddingObj{
			Object:     embed.ObjectEmbedding,
			Index:      i,
			Dimensions: req.Dims,
			Embedding:  encoded,
		}
	}
	return items, true
}

func finalizeTempFile(store *Store, batchID string, f *os.File, bw *bufio.Writer, name, purpose string, ttl time.Duration) (*FileObject, error) {
	if err := bw.Flush(); err != nil {
		return nil, fmt.Errorf("flush %s: %w", name, err)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("sync %s: %w", name, err)
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close %s: %w", name, err)
	}
	if err := os.Chmod(path, filePerm); err != nil {
		return nil, fmt.Errorf("chmod %s: %w", name, err)
	}
	return store.CreateGeneratedFileForBatch(batchID, name, purpose, path, ttl)
}
