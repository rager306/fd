package embed

import "testing"

func TestEstimatePromptTokens(t *testing.T) {
	tests := []struct {
		name  string
		texts []string
		want  int
	}{
		{name: "ascii_multiple_of_four", texts: []string{"abcdefgh"}, want: 2},
		{name: "ascii_truncates", texts: []string{"0123456789abcdefghij"}, want: 5},
		{name: "short_ascii_minimum_one", texts: []string{"a"}, want: 1},
		{name: "empty_string_minimum_one", texts: []string{""}, want: 1},
		{name: "no_texts_minimum_one", texts: nil, want: 1},
		{name: "cyrillic_counts_code_points", texts: []string{"привет"}, want: 1},
		{name: "cyrillic_just_over_four_runes", texts: []string{"абвгд"}, want: 1},
		{name: "cyrillic_multiple_texts_sum_then_divide", texts: []string{"привет", "мир"}, want: 2},
		{name: "mixed_ascii_cyrillic", texts: []string{"hello привет"}, want: 3},
		{name: "multiple_ascii_texts_sum_then_divide", texts: []string{"abc", "defgh"}, want: 2},
		{name: "multiple_texts_exactly_four_runes", texts: []string{"ab", "cd"}, want: 1},
		{name: "multiple_texts_under_four_runes_minimum_one", texts: []string{"a", "b"}, want: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EstimatePromptTokens(tc.texts...); got != tc.want {
				t.Fatalf("EstimatePromptTokens(%q) = %d, want %d", tc.texts, got, tc.want)
			}
		})
	}
}
