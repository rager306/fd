package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fd-api/embed"
	"fd-api/queue"

	"github.com/gin-gonic/gin"
)

func TestQueueSubmitPublishesPendingAndCleansUpOnFull(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := queue.NewResultStore()
	t.Cleanup(func() { _ = store.Close() })
	items := make(chan queue.Item, 1)
	h := NewQueueHandler(store, items, "model", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := gin.New()
	r.POST("/v1/queue", h.Submit)

	submit := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/queue", strings.NewReader(`{"input":["hello"]}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}

	first := submit()
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d; body=%s", first.Code, first.Body.String())
	}
	id := first.Header().Get("X-Request-Id")
	if id == "" {
		t.Fatal("accepted request missing ID")
	}
	if result, ok := store.Get(id); !ok || result.ID != id || result.Status != queue.StatusPending {
		t.Fatalf("pending result = %#v, present %v", result, ok)
	}

	second := submit()
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("full queue status = %d; body=%s", second.Code, second.Body.String())
	}
	if got := store.Size(); got != 1 {
		t.Fatalf("store size after rejection = %d, want 1", got)
	}
	item := <-items
	if item.ID != id {
		t.Fatalf("item ID = %q, want %q", item.ID, id)
	}
	if item.Response != nil {
		t.Fatal("production submit path should not allocate Item.Response")
	}
}

func TestQueueSubmitObserverTracksAcceptedAndBothRejections(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := queue.NewResultStoreWithLimits(8192, 1)
	t.Cleanup(func() { _ = store.Close() })
	items := make(chan queue.Item, 1)
	h := NewQueueHandler(store, items, "model", slog.New(slog.NewTextHandler(io.Discard, nil)))

	var results []string
	h.SetSubmitObserver(func(result string) {
		results = append(results, result)
	})
	r := gin.New()
	r.POST("/v1/queue", h.Submit)

	submit := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/queue", strings.NewReader(`{"input":["hello"]}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}

	first := submit()
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d; body=%s", first.Code, first.Body.String())
	}
	// Second fails ReservePending because maxEntries=1.
	second := submit()
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("reserve rejection status = %d, want 503", second.Code)
	}
	// Release store reservation while keeping channel full so third hits channel-full branch.
	store.DeletePending(first.Header().Get("X-Request-Id"))
	third := submit()
	if third.Code != http.StatusServiceUnavailable {
		t.Fatalf("channel-full rejection status = %d, want 503", third.Code)
	}

	want := []string{queueSubmitAccepted, queueSubmitRejected, queueSubmitRejected}
	if len(results) != len(want) {
		t.Fatalf("observed submits = %v, want %v", results, want)
	}
	for i := range want {
		if results[i] != want[i] {
			t.Fatalf("observed submits = %v, want %v", results, want)
		}
	}
}

func TestQueuePollCoversFailedBase64512AndNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := queue.NewResultStore()
	t.Cleanup(func() { _ = store.Close() })
	items := make(chan queue.Item, 2)
	h := NewQueueHandler(store, items, "test-model", slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := gin.New()
	r.GET("/v1/queue/:id", h.Poll)

	t.Run("not_found", func(t *testing.T) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/queue/0000000000000099", http.NoBody))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", w.Code)
		}
	})

	t.Run("failed", func(t *testing.T) {
		const id = "0000000000000010"
		if !store.ReservePending(id, 1, 1, 1024) {
			t.Fatal("ReservePending failed")
		}
		store.CompleteExisting(id, &queue.Result{Status: queue.StatusFailed, Err: errors.New("tei down")})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/queue/"+id, http.NoBody))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "tei down") {
			t.Fatalf("failed poll body missing error detail: %s", w.Body.String())
		}
	})

	t.Run("completed_512_base64", func(t *testing.T) {
		const id = "0000000000000011"
		if !store.ReservePending(id, 2, 1, 512) {
			t.Fatal("ReservePending failed")
		}
		vec := make([]float32, 512)
		vec[0] = 0.25
		store.CompleteExisting(id, &queue.Result{
			Status:         queue.StatusCompleted,
			Dims:           512,
			EncodingFormat: embed.EncodingFormatBase64,
			PromptTokens:   4,
			Embeddings:     [][]float32{vec},
		})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/queue/"+id, http.NoBody))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var resp struct {
			Data []struct {
				Dimensions int    `json:"dimensions"`
				Embedding  string `json:"embedding"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if len(resp.Data) != 1 || resp.Data[0].Dimensions != 512 {
			t.Fatalf("unexpected response data: %+v", resp.Data)
		}
		raw, err := base64.StdEncoding.DecodeString(resp.Data[0].Embedding)
		if err != nil || len(raw) != 512*4 {
			t.Fatalf("base64 decode len=%d err=%v, want 2048", len(raw), err)
		}
	})
}
