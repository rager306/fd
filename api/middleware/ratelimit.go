package middleware

import (
	"container/list"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"fd-api/embed"
	"fd-api/handlers"
	"fd-api/internal/envutil"

	"github.com/gin-gonic/gin"
)

const (
	defaultIPRateLimitRPM   = 100
	defaultUserRateLimitRPM = 1000
	rateLimitWindowSeconds  = 60
	maxRateLimitKeys        = 10_000

	headerRateLimitLimit     = "X-RateLimit-Limit"
	headerRateLimitRemaining = "X-RateLimit-Remaining"
	headerRateLimitReset     = "X-RateLimit-Reset"
)

type rateBucket struct {
	key    string
	tokens float64
	last   time.Time
}

// RateLimiter is a concurrency-safe per-key token bucket limiter backed by an
// O(1) LRU list so key churn never scans the full map under lock.
type RateLimiter struct {
	limit    int
	limitStr string
	now      func() time.Time
	mu       sync.Mutex
	items    map[string]*list.Element
	lru      list.List
}

// NewRateLimiter constructs a token bucket limiter with rpm capacity/refill.
func NewRateLimiter(rpm int) *RateLimiter {
	if rpm <= 0 {
		rpm = defaultIPRateLimitRPM
	}
	// ⚡ Bolt: Precompute static limit string to avoid strconv.Itoa heap allocation per request.
	return &RateLimiter{limit: rpm, limitStr: strconv.Itoa(rpm), now: time.Now, items: make(map[string]*list.Element)}
}

// IPRateLimitFromEnv returns per-IP rate limiting middleware from env.
func IPRateLimitFromEnv() gin.HandlerFunc {
	return IPRateLimit(rateLimitEnabledFromEnv(), envutil.PositiveInt("FD_RATE_LIMIT_IP_RPM", defaultIPRateLimitRPM))
}

// UserRateLimitFromEnv returns per-user rate limiting middleware from env.
func UserRateLimitFromEnv() gin.HandlerFunc {
	return UserRateLimit(rateLimitEnabledFromEnv(), envutil.PositiveInt("FD_RATE_LIMIT_USER_RPM", defaultUserRateLimitRPM))
}

// IPRateLimit limits requests per client IP when enabled.
func IPRateLimit(enabled bool, rpm int) gin.HandlerFunc {
	limiter := NewRateLimiter(rpm)
	return func(c *gin.Context) {
		if !enabled {
			c.Next()
			return
		}
		if !limiter.allow(c, "ip:"+c.ClientIP()) {
			return
		}
		c.Next()
	}
}

// UserRateLimit limits requests by request.user when enabled and present.
func UserRateLimit(enabled bool, rpm int) gin.HandlerFunc {
	if rpm <= 0 {
		rpm = defaultUserRateLimitRPM
	}
	limiter := NewRateLimiter(rpm)
	return func(c *gin.Context) {
		if !enabled {
			c.Next()
			return
		}
		user := userFromValidatedRequest(c)
		if user == "" {
			c.Next()
			return
		}
		if !limiter.allow(c, "user:"+user) {
			return
		}
		c.Next()
	}
}

func (l *RateLimiter) allow(c *gin.Context, key string) bool {
	l.mu.Lock()
	allowed, remaining, reset, retryAfter := l.take(key)
	l.mu.Unlock()

	setRateLimitHeaders(c, l.limitStr, remaining, reset)
	if allowed {
		return true
	}
	handlers.WriteErrorWithRetryAfter(c, handlers.CodeRateLimitExceeded, "rate_limit", "rate limit exceeded", strconv.Itoa(retryAfter))
	c.Abort()
	return false
}

// take consumes one token from key's bucket. reset is the number of seconds
// until the bucket is full again (X-RateLimit-Reset); retryAfter is the number
// of seconds until the next token is available and is set only for rejected
// requests.
func (l *RateLimiter) take(key string) (allowed bool, remaining, reset, retryAfter int) {
	now := l.now()
	elem := l.items[key]
	var bucket *rateBucket
	if elem == nil {
		l.makeRoomForNewKey(now)
		bucket = &rateBucket{key: key, tokens: float64(l.limit), last: now}
		l.items[key] = l.lru.PushFront(bucket)
	} else {
		bucket = elem.Value.(*rateBucket)
		// Move active keys (both allowed and throttled) to front so key churn
		// evicts oldest inactive entries rather than resetting throttled callers.
		l.lru.MoveToFront(elem)
	}
	refillRate := float64(l.limit) / rateLimitWindowSeconds
	elapsed := now.Sub(bucket.last).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	bucket.tokens = min(float64(l.limit), bucket.tokens+elapsed*refillRate)
	if now.After(bucket.last) {
		bucket.last = now
	}

	if bucket.tokens < 1 {
		retryAfter = int(math.Ceil((1 - bucket.tokens) / refillRate))
		if retryAfter < 1 {
			retryAfter = 1
		}
		return false, 0, int(math.Ceil((float64(l.limit) - bucket.tokens) / refillRate)), retryAfter
	}
	bucket.tokens--
	remaining = int(math.Floor(bucket.tokens))
	reset = int(math.Ceil((float64(l.limit) - bucket.tokens) / refillRate))
	return true, remaining, reset, 0
}

func (l *RateLimiter) makeRoomForNewKey(now time.Time) {
	if len(l.items) < maxRateLimitKeys {
		return
	}
	l.pruneExpiredTail(now)
	if len(l.items) < maxRateLimitKeys {
		return
	}
	if back := l.lru.Back(); back != nil {
		b := back.Value.(*rateBucket)
		l.lru.Remove(back)
		delete(l.items, b.key)
	}
}

func (l *RateLimiter) pruneExpiredTail(now time.Time) {
	expiry := time.Duration(rateLimitWindowSeconds) * time.Second
	for back := l.lru.Back(); back != nil; {
		b := back.Value.(*rateBucket)
		if now.Sub(b.last) < expiry {
			return
		}
		prev := back.Prev()
		l.lru.Remove(back)
		delete(l.items, b.key)
		back = prev
	}
}

func setRateLimitHeaders(c *gin.Context, limitStr string, remaining, reset int) {
	c.Header(headerRateLimitLimit, limitStr)
	c.Header(headerRateLimitRemaining, strconv.Itoa(remaining))
	c.Header(headerRateLimitReset, strconv.Itoa(reset))
}

func userFromValidatedRequest(c *gin.Context) string {
	v, ok := c.Get(handlers.ContextKeyValidatedRequest)
	if !ok {
		return ""
	}
	req, ok := v.(*embed.EmbeddingsRequest)
	if !ok || req.User == nil {
		return ""
	}
	return *req.User
}

func rateLimitEnabledFromEnv() bool {
	return strings.EqualFold(os.Getenv("FD_RATE_LIMIT_ENABLED"), "true")
}
