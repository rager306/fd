// Package openapi serves fd's embedded OpenAPI 3.1 schema for the implemented HTTP surface.
package openapi

import (
	"bytes"
	_ "embed"
	"encoding/json"
)

//go:embed openapi.json
var rawSpecJSON []byte

func init() {
	if !json.Valid(rawSpecJSON) {
		panic("openapi: embedded openapi.json is not valid JSON")
	}
}

// RawJSON returns a copy of the embedded OpenAPI 3.1 JSON document so HTTP
// handlers can serve it directly without per-request reflection marshaling.
func RawJSON() []byte {
	return bytes.Clone(rawSpecJSON)
}

// Spec returns a fresh parsed copy of the fd OpenAPI 3.1 document.
func Spec() map[string]any {
	var doc map[string]any
	if err := json.Unmarshal(rawSpecJSON, &doc); err != nil {
		panic("openapi: unmarshal embedded openapi.json: " + err.Error())
	}
	return doc
}
