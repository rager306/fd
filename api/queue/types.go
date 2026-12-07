// Package queue provides an async bulk-ingestion path for fd embedding
// requests. Submitters POST to /v1/queue and receive a request_id; a
// background worker drains the bounded queue, peeks the shared embedding
// cache, batches remaining misses into bounded TEI calls, and persists
// per-item results in an in-memory store keyed by request_id. Clients poll
// GET /v1/queue/:id to fetch results.
//
// The queue is opt-in (FD_QUEUE_ENABLED, default false) and additive: the
// sync /v1/embeddings path is unchanged.
package queue

import (
	"context"
	"errors"
)

// Status is the lifecycle of a submitted queue item.
type Status string

// Queue item statuses. StatusPending means accepted and awaiting the worker;
// StatusCompleted means embeddings are available; StatusFailed means the
// worker could not produce embeddings for the item.
const (
	StatusPending   Status = "pending"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

// Result holds the outcome of a worker-processed queue item. Embeddings
// has the same length as the original input. Err is nil on success.
type Result struct {
	ID     string
	Status Status
	// Embeddings holds one vector per submitted text, already truncated to
	// the item's requested dimensions.
	Embeddings [][]float32
	// Dims is the dimension count the vectors were truncated to, and the
	// value the poll response must report.
	Dims int
	// EncodingFormat is the caller's requested wire format ("float" or
	// "base64"), reported back on the poll response.
	EncodingFormat string
	PromptTokens   int
	Err            error
	CreatedAt      int64 // unix nanos when submitted
	CompletedAt    int64 // unix nanos when worker finished (0 while pending)
}

// Item is the in-flight value workers consume from the bounded channel.
// Response is optional (nil on the production HTTP submit path; tests may
// provide a buffered channel of size 1 to await completion directly without
// polling ResultStore). SubmitCtx carries the submit request's context.
type Item struct {
	ID             string
	Texts          []string
	Dims           int
	EncodingFormat string
	Response       chan Result // optional; nil in production, buffered 1 in tests
	SubmitCtx      context.Context
	CreatedAt      int64
}

// ErrQueueDisabled indicates the queue feature was queried while the
// FD_QUEUE_ENABLED flag is false. Returned by handlers when the route
// is unavailable.
var ErrQueueDisabled = errors.New("queue feature is disabled")

// ErrQueueFull is returned by handlers when the bounded queue rejects a
// submission because the channel buffer is at capacity.
var ErrQueueFull = errors.New("queue is at capacity")
