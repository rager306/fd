package envutil

import (
	"fmt"
	"os"
	"strings"
)

// ParseBool parses a trimmed, case-insensitive boolean token. Truthy tokens are
// "1", "true", "yes", "on", "y", "t"; falsy tokens are "0", "false", "no",
// "off", "n", "f". Any other value is an error.
func ParseBool(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on", "y", "t":
		return true, nil
	case "0", "false", "no", "off", "n", "f":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value %q", value)
	}
}

// BoolOrDefault returns a bool from the environment or fallback. The value is
// truthy for: "1", "true", "yes", "on", "y", "t" (case-insensitive); falsy for
// "0", "false", "no", "off", "n", "f", "". An unrecognized value returns the
// fallback so misconfiguration cannot silently flip a feature flag.
func BoolOrDefault(key string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}
