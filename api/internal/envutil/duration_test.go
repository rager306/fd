package envutil

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestDurationOrDefaultFallbackWhenUnset(t *testing.T) {
	t.Setenv("FD_TEST_DUR_UNSET", "")
	d := DurationOrDefault("FD_TEST_DUR_UNSET", 30*time.Second)
	if d != 30*time.Second {
		t.Fatalf("unset fallback: got %s, want 30s", d)
	}
}

func TestDurationOrDefaultValidDurations(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"60s", 60 * time.Second},
		{"5m", 5 * time.Minute},
		{"100ms", 100 * time.Millisecond},
		{"0s", 0},
	}
	for _, c := range cases {
		t.Run(c.env, func(t *testing.T) {
			t.Setenv("FD_TEST_DUR", c.env)
			if got := DurationOrDefault("FD_TEST_DUR", 30*time.Second); got != c.want {
				t.Fatalf("env=%q: got %s, want %s", c.env, got, c.want)
			}
		})
	}
}

func TestDurationOrDefaultInvalidFallsBack(t *testing.T) {
	invalid := []string{"30", "notaduration", "-5s", "abc"}
	for _, s := range invalid {
		t.Run(s, func(t *testing.T) {
			t.Setenv("FD_TEST_DUR", s)
			if got := DurationOrDefault("FD_TEST_DUR", 10*time.Second); got != 10*time.Second {
				t.Fatalf("env=%q: got %s, want fallback 10s", s, got)
			}
		})
	}
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
}

func TestRequiredPositiveDurationUnsetReturnsFallback(t *testing.T) {
	const key = "FD_TEST_REQUIRED_DURATION_UNSET"
	unsetEnvForTest(t, key)
	got, err := RequiredPositiveDuration(key, 2*time.Second)
	if err != nil || got != 2*time.Second {
		t.Fatalf("got (%s, %v), want (2s, nil)", got, err)
	}
}

func TestRequiredPositiveDurationRejectsInvalidValues(t *testing.T) {
	const key = "FD_TEST_REQUIRED_DURATION_INVALID"
	cases := []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"zero_duration", "0s"},
		{"zero_bare", "0"},
		{"negative", "-5s"},
		{"malformed", "malformed"},
		{"missing_unit", "15"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(key, c.value)
			got, err := RequiredPositiveDuration(key, 2*time.Second)
			if err == nil || got != 0 {
				t.Fatalf("env=%q: got (%s, %v), want (0, error)", c.value, got, err)
			}
			if !strings.Contains(err.Error(), key+" must be a positive duration") {
				t.Fatalf("err = %v, want message naming %s", err, key)
			}
		})
	}
}

func TestRequiredPositiveDurationAcceptsValidAndTrimmed(t *testing.T) {
	const key = "FD_TEST_REQUIRED_DURATION_VALID"
	valid := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"millis", "250ms", 250 * time.Millisecond},
		{"trimmed", " 1.5s ", 1500 * time.Millisecond},
		{"minutes", "2m", 2 * time.Minute},
	}
	for _, c := range valid {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(key, c.value)
			got, err := RequiredPositiveDuration(key, 2*time.Second)
			if err != nil || got != c.want {
				t.Fatalf("env=%q: got (%s, %v), want (%s, nil)", c.value, got, err, c.want)
			}
		})
	}
}

func TestMillisDurationOrDefault(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", 5 * time.Millisecond},
		{"10", 10 * time.Millisecond},
		{"0", 0},
		{"25ms", 25 * time.Millisecond},
		{"1s", time.Second},
		{"-5", 5 * time.Millisecond},
		{"-5ms", 5 * time.Millisecond},
		{"9223372036855", 5 * time.Millisecond},
		{"18446744073710", 5 * time.Millisecond},
		{"9223372036854775808", 5 * time.Millisecond},
		{"abc", 5 * time.Millisecond},
	}
	for _, c := range cases {
		t.Run("env_"+c.env, func(t *testing.T) {
			t.Setenv("FD_TEST_MS", c.env)
			if got := MillisDurationOrDefault("FD_TEST_MS", 5*time.Millisecond); got != c.want {
				t.Fatalf("env=%q: got %s, want %s", c.env, got, c.want)
			}
		})
	}
}
