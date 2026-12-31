package envutil

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

const maxDurationMillis = math.MaxInt64 / int64(time.Millisecond)

// DurationOrDefault returns a Go duration from the environment or fallback.
// Accepts Go duration strings (s, ms, us, ns, m, h). Returns the fallback
// if the env var is unset, empty, or unparseable.
func DurationOrDefault(key string, fallback time.Duration) time.Duration {
	return parseDurationOrDefault(strings.TrimSpace(os.Getenv(key)), fallback)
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
		if ms < 0 || ms > maxDurationMillis {
			return fallback
		}
		return time.Duration(ms) * time.Millisecond
	}
	return parseDurationOrDefault(value, fallback)
}

// RequiredPositiveDuration returns the fallback only when the variable is
// unset. A configured value must be a strictly positive Go duration.
func RequiredPositiveDuration(key string, fallback time.Duration) (time.Duration, error) {
	value, present := os.LookupEnv(key)
	if !present {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return parsed, nil
}

func parseDurationOrDefault(value string, fallback time.Duration) time.Duration {
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}
