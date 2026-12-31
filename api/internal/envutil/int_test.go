package envutil

import (
	"strconv"
	"strings"
	"testing"
)

func TestIntParsesNonNegativeValues(t *testing.T) {
	t.Setenv("FD_TEST_ENV_INT", "42")
	if got := Int("FD_TEST_ENV_INT", -1); got != 42 {
		t.Fatalf("Int = %d, want 42", got)
	}

	t.Setenv("FD_TEST_ENV_INT", "0")
	if got := Int("FD_TEST_ENV_INT", -1); got != 0 {
		t.Fatalf("Int zero = %d, want 0", got)
	}
}

func TestIntFallsBackForInvalidValues(t *testing.T) {
	for _, value := range []string{"", "-1", "12ms", strings.Repeat("9", 100)} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("FD_TEST_ENV_INT", value)
			if got := Int("FD_TEST_ENV_INT", 7); got != 7 {
				t.Fatalf("Int(%q) = %d, want fallback", value, got)
			}
		})
	}
}

func TestIntTrimsWhitespace(t *testing.T) {
	t.Setenv("FD_TEST_ENV_INT", " 12 ")
	if got := Int("FD_TEST_ENV_INT", 7); got != 12 {
		t.Fatalf("Int trimmed = %d, want 12", got)
	}
}

func TestPositiveIntFallsBackForZeroAndInvalidValues(t *testing.T) {
	for _, value := range []string{"", "0", "-1", "bad"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("FD_TEST_POSITIVE_INT", value)
			if got := PositiveInt("FD_TEST_POSITIVE_INT", 9); got != 9 {
				t.Fatalf("PositiveInt(%q) = %d, want fallback", value, got)
			}
		})
	}
}

func TestPositiveIntParsesPositiveValues(t *testing.T) {
	t.Setenv("FD_TEST_POSITIVE_INT", strconv.Itoa(11))
	if got := PositiveInt("FD_TEST_POSITIVE_INT", 9); got != 11 {
		t.Fatalf("PositiveInt = %d, want 11", got)
	}
}

func TestRequiredPositiveInt(t *testing.T) {
	const key = "FD_TEST_REQUIRED_POSITIVE_INT"
	for _, value := range []string{"", "0", "-1", "bad", strings.Repeat("9", 100)} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := RequiredPositiveInt(key, 9); err == nil {
				t.Fatalf("expected error for %q", value)
			}
		})
	}
	t.Setenv(key, " 12 ")
	if value, err := RequiredPositiveInt(key, 9); err != nil || value != 12 {
		t.Fatalf("value=%d err=%v", value, err)
	}
}

func TestInt64ParsesNonNegativeValues(t *testing.T) {
	t.Setenv("FD_TEST_ENV_INT64", "536870912")
	if got := Int64("FD_TEST_ENV_INT64", -1); got != 536870912 {
		t.Fatalf("Int64 = %d, want 536870912", got)
	}

	t.Setenv("FD_TEST_ENV_INT64", "0")
	if got := Int64("FD_TEST_ENV_INT64", -1); got != 0 {
		t.Fatalf("Int64 zero = %d, want 0", got)
	}
}

func TestInt64FallsBackForInvalidValues(t *testing.T) {
	for _, value := range []string{"", "-1", "12ms", "9223372036854775808"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("FD_TEST_ENV_INT64", value)
			if got := Int64("FD_TEST_ENV_INT64", 7); got != 7 {
				t.Fatalf("Int64(%q) = %d, want fallback", value, got)
			}
		})
	}
}

func TestInt64TrimsWhitespace(t *testing.T) {
	t.Setenv("FD_TEST_ENV_INT64", " 12 ")
	if got := Int64("FD_TEST_ENV_INT64", 7); got != 12 {
		t.Fatalf("Int64 trimmed = %d, want 12", got)
	}
}

func TestRequiredPositiveInt64UnsetReturnsFallback(t *testing.T) {
	const key = "FD_TEST_REQUIRED_POSITIVE_INT64_UNSET"
	unsetEnvForTest(t, key)
	got, err := RequiredPositiveInt64(key, 64)
	if err != nil || got != 64 {
		t.Fatalf("got (%d, %v), want (64, nil)", got, err)
	}
}

func TestRequiredPositiveInt64RejectsInvalidValues(t *testing.T) {
	const key = "FD_TEST_REQUIRED_POSITIVE_INT64_INVALID"
	cases := []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"zero", "0"},
		{"negative", "-1"},
		{"malformed", "12ms"},
		{"overflow", "9223372036854775808"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(key, c.value)
			got, err := RequiredPositiveInt64(key, 64)
			if err == nil || got != 0 {
				t.Fatalf("env=%q: got (%d, %v), want (0, error)", c.value, got, err)
			}
			if !strings.Contains(err.Error(), key+" must be a positive integer") {
				t.Fatalf("err = %v, want message naming %s", err, key)
			}
		})
	}
}

func TestRequiredPositiveInt64AcceptsValidAndTrimmed(t *testing.T) {
	const key = "FD_TEST_REQUIRED_POSITIVE_INT64_VALID"
	for _, want := range []int64{1, 1048576, 9223372036854775807} {
		t.Run("valid_"+strconv.FormatInt(want, 10), func(t *testing.T) {
			t.Setenv(key, " "+strconv.FormatInt(want, 10)+" ")
			got, err := RequiredPositiveInt64(key, 64)
			if err != nil || got != want {
				t.Fatalf("got (%d, %v), want (%d, nil)", got, err, want)
			}
		})
	}
}

func TestOptionalPositiveInt64UnsetAndBlankReturnZero(t *testing.T) {
	const key = "FD_TEST_OPTIONAL_POSITIVE_INT64_BLANK"
	t.Run("unset", func(t *testing.T) {
		unsetEnvForTest(t, key)
		got, err := OptionalPositiveInt64(key)
		if err != nil || got != 0 {
			t.Fatalf("got (%d, %v), want (0, nil)", got, err)
		}
	})
	for _, value := range []string{"", "   "} {
		t.Run("blank_"+strconv.Quote(value), func(t *testing.T) {
			t.Setenv(key, value)
			got, err := OptionalPositiveInt64(key)
			if err != nil || got != 0 {
				t.Fatalf("blank %q: got (%d, %v), want (0, nil)", value, got, err)
			}
		})
	}
}

func TestOptionalPositiveInt64RejectsInvalidValues(t *testing.T) {
	const key = "FD_TEST_OPTIONAL_POSITIVE_INT64_INVALID"
	for _, value := range []string{"0", "-1", "bad", "9223372036854775808"} {
		t.Run("invalid_"+value, func(t *testing.T) {
			t.Setenv(key, value)
			got, err := OptionalPositiveInt64(key)
			if err == nil || got != 0 {
				t.Fatalf("invalid %q: got (%d, %v), want (0, error)", value, got, err)
			}
			if !strings.Contains(err.Error(), key+" must be a positive integer") {
				t.Fatalf("err = %v, want message naming %s", err, key)
			}
		})
	}
}

func TestOptionalPositiveInt64AcceptsTrimmedPositive(t *testing.T) {
	const key = "FD_TEST_OPTIONAL_POSITIVE_INT64_VALID"
	t.Setenv(key, " 42 ")
	got, err := OptionalPositiveInt64(key)
	if err != nil || got != 42 {
		t.Fatalf("got (%d, %v)", got, err)
	}
}
