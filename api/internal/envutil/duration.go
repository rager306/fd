package envutil

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// DurationOrDefault returns a Go duration from the environment or fallback.
// Accepts Go duration strings (s, ms, us, ns, m, h). Returns the fallback
// if the env var is unset, empty, or unparseable.
func DurationOrDefault(key string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}

// MillisDurationOrDefault parses a millisecond window from the environment.
// Accepts either bare non-negative integer milliseconds (e.g. "10") or Go
// duration strings (e.g. "10ms"). Returns fallback if unset or invalid.
func MillisDurationOrDefault(key string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	if ms, err := strconv.ParseInt(value, 10, 64); err == nil {
		if ms < 0 {
			return fallback
		}
		return time.Duration(ms) * time.Millisecond
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}
