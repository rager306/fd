package envutil

import (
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
