package handlers

import (
	"compress/flate"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fd-api/batch"

	"github.com/gin-gonic/gin"
)

const (
	defaultBatchIOTimeout      = 10 * time.Minute
	defaultListLimit           = 20
	maxListLimit               = 100
	minIngestStreamBytes       = 512 << 20 // 512 MiB ceiling for base64 vector ingest streams
	multipartOverheadBytes     = 4 << 20   // 4 MiB margin for multipart headers/boundaries
	defaultBatchFilename       = "batch.jsonl"
	jsonFieldObject            = "object"
	jsonFieldData              = "data"
	cacheControlPrivateNoStore = "private, no-store"
)

// BatchFilesHandler serves the OpenAI-compatible persistent batch API
// (/v1/files and /v1/batches) plus the vendor-agnostic GPU burst endpoints
// (/v1/batches/:id/misses and /v1/batches/:id/ingest).
type BatchFilesHandler struct {
	manager   *batch.Manager
	ioTimeout time.Duration
	logger    *slog.Logger
}

// NewBatchFilesHandler constructs a handler backed by manager.
func NewBatchFilesHandler(manager *batch.Manager, ioTimeout time.Duration, logger *slog.Logger) *BatchFilesHandler {
	if ioTimeout <= 0 {
		ioTimeout = defaultBatchIOTimeout
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &BatchFilesHandler{
		manager:   manager,
		ioTimeout: ioTimeout,
		logger:    logger.With("component", "batch_http"),
	}
}

// UploadFile handles POST /v1/files for both OpenAI multipart/form-data uploads
// and raw JSONL streams (with optional Content-Encoding: gzip).
func (h *BatchFilesHandler) UploadFile(c *gin.Context) {
	h.extendDeadline(c, true)

	ct := strings.ToLower(strings.TrimSpace(c.GetHeader("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		h.uploadMultipartFile(c)
		return
	}
	h.uploadRawFile(c)
}

func (h *BatchFilesHandler) uploadMultipartFile(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, h.manager.Config().MaxFileBytes+multipartOverheadBytes)
	mr, err := c.Request.MultipartReader()
	if err != nil {
		WriteError(c, CodeInvalidJSON, "file", "invalid multipart form upload")
		return
	}
	purpose := strings.TrimSpace(c.Query("purpose"))
	var saved *batch.FileObject
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			h.cleanupPartialUpload(saved)
			writeMultipartReadError(c, err)
			return
		}
		if !h.consumeMultipartPart(c, part, &purpose, &saved) {
			return
		}
	}
	if saved == nil {
		WriteError(c, CodeInputRequired, "file", "multipart form field 'file' is required")
		return
	}
	if purpose != "" && purpose != batch.FilePurposeBatch {
		h.cleanupPartialUpload(saved)
		WriteError(c, CodeInvalidJSON, "purpose", fmt.Sprintf("purpose must be %q", batch.FilePurposeBatch))
		return
	}
	c.JSON(http.StatusOK, saved)
}

func (h *BatchFilesHandler) consumeMultipartPart(c *gin.Context, part interface {
	io.ReadCloser
	FormName() string
	FileName() string
}, purpose *string, saved **batch.FileObject) bool {
	defer func() { _ = part.Close() }()
	switch part.FormName() {
	case "purpose":
		raw, readErr := io.ReadAll(io.LimitReader(part, 128))
		if readErr != nil {
			h.cleanupPartialUpload(*saved)
			writeMultipartReadError(c, readErr)
			return false
		}
		*purpose = strings.TrimSpace(string(raw))
	case "file":
		if *saved != nil {
			return true
		}
		effectivePurpose := *purpose
		if effectivePurpose == "" {
			effectivePurpose = batch.FilePurposeBatch
		}
		obj, saveErr := h.manager.UploadFile(part.FileName(), effectivePurpose, part)
		if saveErr != nil {
			writeBatchError(c, "file", saveErr)
			return false
		}
		*saved = obj
	}
	return true
}

func writeMultipartReadError(c *gin.Context, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		WriteError(c, CodePayloadTooLarge, "file", fmt.Sprintf("multipart upload exceeds max %d bytes", maxBytesErr.Limit))
		return
	}
	WriteError(c, CodeInvalidJSON, "file", "failed to read multipart upload")
}

func (h *BatchFilesHandler) cleanupPartialUpload(saved *batch.FileObject) {
	if saved == nil {
		return
	}
	_ = h.manager.Store().DeleteFile(saved.ID)
}

func (h *BatchFilesHandler) uploadRawFile(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, h.manager.Config().MaxFileBytes+multipartOverheadBytes)
	reader, closer, err := maybeGunzipReader(c)
	if err != nil {
		writeGunzipError(c, "file", err)
		return
	}
	defer func() { _ = closer.Close() }()

	filename := strings.TrimSpace(c.Query("filename"))
	if filename == "" {
		filename = defaultBatchFilename
	}
	purpose := strings.TrimSpace(c.Query("purpose"))
	obj, err := h.manager.UploadFile(filename, purpose, reader)
	if err != nil {
		writeBatchError(c, "file", err)
		return
	}
	c.JSON(http.StatusOK, obj)
}

// ListFiles handles GET /v1/files.
func (h *BatchFilesHandler) ListFiles(c *gin.Context) {
	c.Header("Cache-Control", cacheControlPrivateNoStore)
	limit, err := parseListLimit(c)
	if err != nil {
		WriteError(c, CodeInvalidJSON, "limit", err.Error())
		return
	}
	files := h.manager.Store().ListFiles()
	purposeFilter := strings.TrimSpace(c.Query("purpose"))
	if purposeFilter != "" {
		filtered := make([]*batch.FileObject, 0, len(files))
		for _, f := range files {
			if f.Purpose == purposeFilter {
				filtered = append(filtered, f)
			}
		}
		files = filtered
	}
	hasMore := len(files) > limit
	if hasMore {
		files = files[:limit]
	}
	resp := gin.H{
		jsonFieldObject: batch.ObjectList,
		jsonFieldData:   files,
		"limit":         limit,
		"has_more":      hasMore,
	}
	if len(files) > 0 {
		resp["first_id"] = files[0].ID
		resp["last_id"] = files[len(files)-1].ID
	}
	c.JSON(http.StatusOK, resp)
}

// GetFile handles GET /v1/files/:id.
func (h *BatchFilesHandler) GetFile(c *gin.Context) {
	c.Header("Cache-Control", cacheControlPrivateNoStore)
	obj, err := h.manager.Store().GetFile(c.Param("id"))
	if err != nil {
		writeBatchError(c, "id", err)
		return
	}
	c.JSON(http.StatusOK, obj)
}

// DownloadFileContent handles GET /v1/files/:id/content by streaming directly
// from disk without buffering the file in memory.
func (h *BatchFilesHandler) DownloadFileContent(c *gin.Context) {
	h.extendDeadline(c, false)

	f, meta, err := h.manager.Store().OpenFile(c.Param("id"))
	if err != nil {
		writeBatchError(c, "id", err)
		return
	}
	defer func() { _ = f.Close() }()

	safeName := sanitizeContentDispositionFilename(meta.Filename)
	c.Header("Content-Type", "application/jsonl; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", safeName))
	c.Header("Cache-Control", cacheControlPrivateNoStore)
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, f); err != nil {
		h.logger.Debug("stream file content aborted", "file_id", meta.ID, "error", err)
	}
}

// DeleteFile handles DELETE /v1/files/:id.
func (h *BatchFilesHandler) DeleteFile(c *gin.Context) {
	id := c.Param("id")
	if err := h.manager.Store().DeleteFile(id); err != nil {
		writeBatchError(c, "id", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":            id,
		jsonFieldObject: batch.ObjectFile,
		"deleted":       true,
	})
}

// CreateBatch handles POST /v1/batches using stdlib encoding/json decoding so
// error classification stays identical with and without -tags=go_json.
func (h *BatchFilesHandler) CreateBatch(c *gin.Context) {
	h.extendDeadline(c, false)

	var req batch.CreateBatchRequest
	dec := json.NewDecoder(c.Request.Body)
	if err := dec.Decode(&req); err != nil {
		writeDecodeBatchRequestError(c, err)
		return
	}
	if strings.TrimSpace(req.InputFileID) == "" {
		WriteError(c, CodeInputRequired, "input_file_id", "input_file_id is required")
		return
	}
	if strings.TrimSpace(req.Endpoint) == "" {
		WriteError(c, CodeInputRequired, "endpoint", "endpoint is required")
		return
	}
	job, err := h.manager.CreateBatch(c.Request.Context(), req)
	if err != nil {
		param := ""
		if errors.Is(err, batch.ErrNotFound) || errors.Is(err, batch.ErrInvalidID) {
			param = "input_file_id"
		}
		writeBatchError(c, param, err)
		return
	}
	c.JSON(http.StatusOK, job)
}

func writeDecodeBatchRequestError(c *gin.Context, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		WriteError(c, CodePayloadTooLarge, "", fmt.Sprintf("request body exceeds max %d bytes", maxBytesErr.Limit))
		return
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		WriteError(c, CodeInvalidJSON, typeErr.Field, fmt.Sprintf("invalid JSON field %q: expected %s", typeErr.Field, typeErr.Type))
		return
	}
	WriteError(c, CodeInvalidJSON, "", "invalid JSON request body")
}

func parseListLimit(c *gin.Context) (int, error) {
	raw, ok := c.GetQuery("limit")
	if !ok {
		return defaultListLimit, nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || parsed < 1 || parsed > maxListLimit {
		return 0, fmt.Errorf("limit must be an integer between 1 and %d", maxListLimit)
	}
	return parsed, nil
}

// ListBatches handles GET /v1/batches.
func (h *BatchFilesHandler) ListBatches(c *gin.Context) {
	c.Header("Cache-Control", cacheControlPrivateNoStore)
	limit, err := parseListLimit(c)
	if err != nil {
		WriteError(c, CodeInvalidJSON, "limit", err.Error())
		return
	}
	all := h.manager.Store().ListBatches()
	hasMore := len(all) > limit
	if hasMore {
		all = all[:limit]
	}
	resp := gin.H{
		jsonFieldObject: batch.ObjectList,
		jsonFieldData:   all,
		"limit":         limit,
		"has_more":      hasMore,
	}
	if len(all) > 0 {
		resp["first_id"] = all[0].ID
		resp["last_id"] = all[len(all)-1].ID
	}
	c.JSON(http.StatusOK, resp)
}

// GetBatch handles GET /v1/batches/:id.
func (h *BatchFilesHandler) GetBatch(c *gin.Context) {
	c.Header("Cache-Control", cacheControlPrivateNoStore)
	job, err := h.manager.Store().GetBatch(c.Param("id"))
	if err != nil {
		writeBatchError(c, "id", err)
		return
	}
	c.JSON(http.StatusOK, job)
}

// CancelBatch handles POST /v1/batches/:id/cancel.
func (h *BatchFilesHandler) CancelBatch(c *gin.Context) {
	job, err := h.manager.CancelBatch(c.Param("id"))
	if err != nil {
		writeBatchError(c, "id", err)
		return
	}
	c.JSON(http.StatusOK, job)
}

// ExportMisses handles GET /v1/batches/:id/misses by streaming the golden
// canary corpus followed by deduplicated cache misses as NDJSON.
func (h *BatchFilesHandler) ExportMisses(c *gin.Context) {
	h.extendDeadline(c, false)

	sw := &lazyNDJSONWriter{c: c}
	if err := h.manager.ExportMisses(c.Request.Context(), c.Param("id"), sw); err != nil {
		if !sw.started {
			writeBatchError(c, "id", err)
			return
		}
		h.logger.Warn("misses stream interrupted after headers sent", "batch_id", c.Param("id"), "error", err)
		return
	}
	if !sw.started {
		sw.start()
	}
}

// IngestVectors handles POST /v1/batches/:id/ingest for external GPU burst
// workers, enforcing the Golden-Vector Parity Gate before Valkey backfill.
func (h *BatchFilesHandler) IngestVectors(c *gin.Context) {
	h.extendDeadline(c, true)

	maxStream := h.maxIngestStreamBytes()
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxStream)
	reader, closer, err := maybeGunzipReader(c)
	if err != nil {
		writeGunzipError(c, "body", err)
		return
	}
	defer func() { _ = closer.Close() }()

	bounded := &strictLimitReader{r: reader, remaining: maxStream}
	summary, err := h.manager.IngestVectors(c.Request.Context(), c.Param("id"), bounded)
	if bounded.exceeded {
		WriteError(c, CodePayloadTooLarge, "body", fmt.Sprintf("ingest stream exceeds max %d bytes", maxStream))
		return
	}
	if err != nil {
		if errors.Is(err, batch.ErrParityMismatch) {
			msg := err.Error()
			if summary != nil && summary.Parity.Checked > 0 {
				msg = fmt.Sprintf(
					"golden-vector parity gate rejected ingest (checked=%d, min_cosine=%.6f, max_l2_diff=%.6f): %s",
					summary.Parity.Checked,
					summary.Parity.MinCosine,
					summary.Parity.MaxL2Diff,
					summary.Parity.FailureReason,
				)
			}
			WriteError(c, CodeParityMismatch, "embedding", msg)
			return
		}
		writeBatchError(c, "body", err)
		return
	}
	c.JSON(http.StatusOK, summary)
}

func (h *BatchFilesHandler) maxIngestStreamBytes() int64 {
	if h.manager.Config().MaxFileBytes > 0 && h.manager.Config().MaxFileBytes < minIngestStreamBytes/4 {
		return max(h.manager.Config().MaxFileBytes*4, 64<<10)
	}
	return max(h.manager.Config().MaxFileBytes*4, minIngestStreamBytes)
}

type strictLimitReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (s *strictLimitReader) Read(p []byte) (int, error) {
	if s.remaining < 0 {
		s.exceeded = true
		return 0, fmt.Errorf("%w: ingest stream exceeded limit", batch.ErrFileTooLarge)
	}
	if int64(len(p)) > s.remaining+1 {
		p = p[:s.remaining+1]
	}
	n, err := s.r.Read(p)
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		s.remaining = -1
		s.exceeded = true
		return 0, fmt.Errorf("%w: ingest body exceeded %d bytes", batch.ErrFileTooLarge, maxBytesErr.Limit)
	}
	s.remaining -= int64(n)
	if s.remaining < 0 {
		s.exceeded = true
		return 0, fmt.Errorf("%w: ingest stream exceeded limit", batch.ErrFileTooLarge)
	}
	return n, err
}

func (h *BatchFilesHandler) extendDeadline(c *gin.Context, extendRead bool) {
	rc := http.NewResponseController(c.Writer)
	deadline := time.Now().Add(h.ioTimeout)
	if extendRead {
		if err := rc.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
			h.logger.Debug("extend read deadline failed", "error", err)
		}
	}
	if err := rc.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.logger.Debug("extend write deadline failed", "error", err)
	}
}

func maybeGunzipReader(c *gin.Context) (io.Reader, io.Closer, error) {
	if strings.EqualFold(strings.TrimSpace(c.GetHeader("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(c.Request.Body)
		if err != nil {
			return nil, nil, err
		}
		return gz, gz, nil
	}
	return c.Request.Body, io.NopCloser(nil), nil
}

func sanitizeContentDispositionFilename(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return defaultBatchFilename
	}
	var b strings.Builder
	for _, r := range base {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && r != ';' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return defaultBatchFilename
	}
	return b.String()
}

type lazyNDJSONWriter struct {
	c       *gin.Context
	started bool
}

func (w *lazyNDJSONWriter) start() {
	if w.started {
		return
	}
	w.started = true
	w.c.Header("Content-Type", "application/x-ndjson; charset=utf-8")
	w.c.Header("Cache-Control", cacheControlPrivateNoStore)
	w.c.Status(http.StatusOK)
}

func (w *lazyNDJSONWriter) Write(p []byte) (int, error) {
	w.start()
	return w.c.Writer.Write(p)
}

func writeGunzipError(c *gin.Context, param string, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		WriteError(c, CodePayloadTooLarge, param, fmt.Sprintf("request body exceeds max %d bytes", maxBytesErr.Limit))
		return
	}
	WriteError(c, CodeInvalidJSON, param, "invalid gzip request body")
}

func writeBatchError(c *gin.Context, param string, err error) {
	var maxBytesErr *http.MaxBytesError
	var corrupt flate.CorruptInputError
	switch {
	case errors.As(err, &maxBytesErr):
		WriteError(c, CodePayloadTooLarge, param, fmt.Sprintf("request body exceeds max %d bytes", maxBytesErr.Limit))
	case errors.Is(err, batch.ErrNotFound), errors.Is(err, batch.ErrInvalidID):
		WriteError(c, CodeNotFound, param, "batch resource not found")
	case errors.Is(err, batch.ErrFileInUse), errors.Is(err, batch.ErrInvalidState):
		WriteError(c, CodeConflict, param, err.Error())
	case errors.Is(err, batch.ErrFileTooLarge), errors.Is(err, batch.ErrStorageQuotaExceeded):
		WriteError(c, CodePayloadTooLarge, param, err.Error())
	case errors.Is(err, batch.ErrTooManyRequests):
		WriteError(c, CodeBatchTooLarge, param, err.Error())
	case errors.Is(err, batch.ErrInvalidBatchFile),
		errors.Is(err, gzip.ErrChecksum),
		errors.Is(err, gzip.ErrHeader),
		errors.Is(err, io.ErrUnexpectedEOF),
		errors.As(err, &corrupt):
		WriteError(c, CodeInvalidJSON, param, err.Error())
	case errors.Is(err, batch.ErrParityMismatch):
		WriteError(c, CodeParityMismatch, param, err.Error())
	default:
		WriteError(c, CodeInternalError, "", "batch operation failed")
	}
}
