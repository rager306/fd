package embed

import "unicode/utf8"

// EstimatePromptTokens returns the shared OpenAI-compatible prompt token
// estimate used by the sync, queue, and batch paths: the total number of
// Unicode code points across all supplied texts divided by 4, with a minimum
// of 1.
func EstimatePromptTokens(texts ...string) int {
	totalRunes := 0
	for _, text := range texts {
		totalRunes += utf8.RuneCountInString(text)
	}
	tokens := totalRunes / 4
	if tokens < 1 {
		return 1
	}
	return tokens
}
