package middleware

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fd-api/embed"
	"fd-api/handlers"

	"github.com/gin-gonic/gin"
)

func TestRateLimiterPrunesExpiredBuckets(t *testing.T) {
	limiter := NewRateLimiter(1)
	now := time.Unix(1_700_000_000, 0)
	limiter.now = func() time.Time { return now }

	for i := 0; i < maxRateLimitKeys; i++ {
		limiter.take(fmt.Sprintf("ip:%d", i))
	}
	if len(limiter.items) != maxRateLimitKeys {
		t.Fatalf("setup len(items) = %d, want %d", len(limiter.items), maxRateLimitKeys)
	}

	now = now.Add(2 * rateLimitWindowSeconds * time.Second)
	limiter.take("ip:fresh")
	if len(limiter.items) > maxRateLimitKeys {
		t.Fatalf("len(items) = %d, want <= %d after pruning expired buckets", len(limiter.items), maxRateLimitKeys)
	}
	if _, ok := limiter.items["ip:fresh"]; !ok {
		t.Fatalf("fresh key was not retained after pruning")
	}
}

func TestIPRateLimitRejectsRequestAfterLimit(t *testing.T) {
	r := rateLimitTestRouter(IPRateLimit(true, 100), nil)
	var last *httptest.ResponseRecorder
	for i := 0; i < 101; i++ {
		last = performRateLimitRequest(r, "", "127.0.0.1:1234")
	}
	if last.Code != http.StatusTooManyRequests {
		t.Fatalf("101st status = %d, want 429; body=%s", last.Code, last.Body.String())
	}
	assertRateLimitHeaders(t, last, "100", "0", "60", "1")
	assertRateLimitEnvelope(t, last)
}

func TestRateLimiterRetryAfterCountsDownToNextToken(t *testing.T) {
	limiter := NewRateLimiter(1)
	now := time.Unix(1_700_000_000, 0)
	limiter.now = func() time.Time { return now }

	if allowed, _, _, _ := limiter.take("ip:a"); !allowed {
		t.Fatal("first request should be allowed")
	}
	allowed, remaining, reset, retryAfter := limiter.take("ip:a")
	if allowed {
		t.Fatal("second immediate request should be rejected")
	}
	if remaining != 0 {
		t.Fatalf("remaining = %d, want 0", remaining)
	}
	if reset != 60 {
		t.Fatalf("reset = %d, want 60", reset)
	}
	if retryAfter != 60 {
		t.Fatalf("retryAfter = %d, want 60", retryAfter)
	}

	now = now.Add(30 * time.Second)
	allowed, _, reset, retryAfter = limiter.take("ip:a")
	if allowed {
		t.Fatal("request before the token refills should be rejected")
	}
	if reset != 30 {
		t.Fatalf("reset after 30s = %d, want 30", reset)
	}
	if retryAfter != 30 {
		t.Fatalf("retryAfter after 30s = %d, want 30", retryAfter)
	}
}

func TestIPRateLimitSeparatesClientIPs(t *testing.T) {
	r := rateLimitTestRouter(IPRateLimit(true, 1), nil)
	first := performRateLimitRequest(r, "", "127.0.0.1:1234")
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", first.Code)
	}
	secondIP := performRateLimitRequest(r, "", "127.0.0.2:1234")
	if secondIP.Code != http.StatusOK {
		t.Fatalf("second IP status = %d, want 200", secondIP.Code)
	}
	sameIP := performRateLimitRequest(r, "", "127.0.0.1:1234")
	if sameIP.Code != http.StatusTooManyRequests {
		t.Fatalf("same IP status = %d, want 429", sameIP.Code)
	}
}

func TestUserRateLimitSeparatesUsers(t *testing.T) {
	r := rateLimitTestRouter(nil, UserRateLimit(true, 1))
	first := performRateLimitRequest(r, "alice", "127.0.0.1:1234")
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", first.Code)
	}
	bob := performRateLimitRequest(r, "bob", "127.0.0.1:1234")
	if bob.Code != http.StatusOK {
		t.Fatalf("bob status = %d, want 200", bob.Code)
	}
	aliceAgain := performRateLimitRequest(r, "alice", "127.0.0.1:1234")
	if aliceAgain.Code != http.StatusTooManyRequests {
		t.Fatalf("alice again status = %d, want 429", aliceAgain.Code)
	}
}

func TestRateLimitDisabledDoesNotSetHeadersOrReject(t *testing.T) {
	r := rateLimitTestRouter(IPRateLimit(false, 1), nil)
	first := performRateLimitRequest(r, "", "127.0.0.1:1234")
	second := performRateLimitRequest(r, "", "127.0.0.1:1234")
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("disabled limiter statuses = %d/%d, want 200/200", first.Code, second.Code)
	}
	if got := second.Header().Get(headerRateLimitLimit); got != "" {
		t.Fatalf("rate limit header = %q, want empty when disabled", got)
	}
}

func rateLimitTestRouter(ipMiddleware, userMiddleware gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if ipMiddleware != nil {
		r.Use(ipMiddleware)
	}
	r.POST("/v1/embeddings", func(c *gin.Context) {
		user := c.GetHeader("X-Test-User")
		if user != "" {
			c.Set(handlers.ContextKeyValidatedRequest, &embed.EmbeddingsRequest{User: &user})
		}
		if userMiddleware != nil {
			userMiddleware(c)
			if c.IsAborted() {
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	return r
}

func performRateLimitRequest(r http.Handler, user, remoteAddr string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", http.NoBody)
	req.RemoteAddr = remoteAddr
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	r.ServeHTTP(w, req)
	return w
}

func assertRateLimitHeaders(t *testing.T, w *httptest.ResponseRecorder, wantLimit, wantRemaining, wantReset, wantRetryAfter string) {
	t.Helper()
	if got := w.Header().Get(headerRateLimitLimit); got != wantLimit {
		t.Fatalf("%s = %q, want %q", headerRateLimitLimit, got, wantLimit)
	}
	if got := w.Header().Get(headerRateLimitRemaining); got != wantRemaining {
		t.Fatalf("%s = %q, want %q", headerRateLimitRemaining, got, wantRemaining)
	}
	if got := w.Header().Get(headerRateLimitReset); got != wantReset {
		t.Fatalf("%s = %q, want %q", headerRateLimitReset, got, wantReset)
	}
	if got := w.Header().Get("Retry-After"); got != wantRetryAfter {
		t.Fatalf("Retry-After = %q, want %q", got, wantRetryAfter)
	}
}

func assertRateLimitEnvelope(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	var resp handlers.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal envelope: %v; body=%s", err, w.Body.String())
	}
	if resp.Error.Code != handlers.CodeRateLimitExceeded {
		t.Fatalf("error.code = %q, want %q", resp.Error.Code, handlers.CodeRateLimitExceeded)
	}
	if resp.Error.Type != handlers.TypeRateLimitError {
		t.Fatalf("error.type = %q, want %q", resp.Error.Type, handlers.TypeRateLimitError)
	}
}

func TestRateLimiterBackwardClockStepDoesNotCorruptTokens(t *testing.T) {
	limiter := NewRateLimiter(10)
	now := time.Unix(1_700_000_100, 0)
	limiter.now = func() time.Time { return now }

	allowed, rem1, _, _ := limiter.take("ip:clock")
	if !allowed || rem1 != 9 {
		t.Fatalf("first take = (%v, %d), want (true, 9)", allowed, rem1)
	}

	now = now.Add(-30 * time.Second)
	allowed, rem2, _, _ := limiter.take("ip:clock")
	if !allowed || rem2 != 8 {
		t.Fatalf("after backward clock step = (%v, %d), want (true, 8)", allowed, rem2)
	}
}

func TestRateLimiterLRUKeepsActiveThrottledKeyHotUnderChurn(t *testing.T) {
	limiter := NewRateLimiter(1)
	now := time.Unix(1_700_000_000, 0)
	limiter.now = func() time.Time { return now }

	if allowed, _, _, _ := limiter.take("ip:hot"); !allowed {
		t.Fatal("initial hot take should succeed")
	}
	for i := 0; i < maxRateLimitKeys-1; i++ {
		limiter.take(fmt.Sprintf("ip:fill-%d", i))
	}
	// Rejected hit still touches ip:hot and moves it to the front.
	if allowed, _, _, _ := limiter.take("ip:hot"); allowed {
		t.Fatal("second hot take should be rejected")
	}
	// Churn one new key; oldest inactive fill-0 should evict, not ip:hot.
	limiter.take("ip:new")
	if _, ok := limiter.items["ip:hot"]; !ok {
		t.Fatal("actively throttled ip:hot was evicted under churn")
	}
	if _, ok := limiter.items["ip:fill-0"]; ok {
		t.Fatal("oldest inactive key ip:fill-0 should have been evicted")
	}
}

func TestUserRateLimitZeroRPMUsesUserDefault(t *testing.T) {
	r := rateLimitTestRouter(nil, UserRateLimit(true, 0))
	w := performRateLimitRequest(r, "alice", "127.0.0.1:1234")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := w.Header().Get(headerRateLimitLimit); got != "1000" {
		t.Fatalf("X-RateLimit-Limit = %q, want 1000", got)
	}
}

func BenchmarkRateLimiterChurn10K(b *testing.B) {
	const churnKeys = maxRateLimitKeys + 4096
	keys := make([]string, churnKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("ip:10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255)
	}

	limiter := NewRateLimiter(100)
	now := time.Unix(1_700_000_000, 0)
	limiter.now = func() time.Time { return now }
	// Fill to capacity with active keys so every unseen key triggers eviction.
	for i := 0; i < maxRateLimitKeys; i++ {
		limiter.take(keys[i])
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		limiter.take(keys[(maxRateLimitKeys+i)%churnKeys])
	}
}
