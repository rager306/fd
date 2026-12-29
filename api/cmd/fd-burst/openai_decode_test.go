package main

import (
	"fmt"
	"testing"
)

type openAIItemSpec struct {
	index  int
	vector string
}

type decodedOpenAIExpectation struct {
	got    []string
	first  string
	second string
}

type invalidOpenAIEmbedding struct {
	name string
	body string
}

func TestDecodeOpenAIEmbeddingsIndexValidation(t *testing.T) {
	vecA, err := encodeFloat32Base64(floatVector{0.03125, 0.03125})
	if err != nil {
		t.Fatal(err)
	}
	vecB, err := encodeFloat32Base64(floatVector{0.0625, 0.0625})
	if err != nil {
		t.Fatal(err)
	}
	validReversed := []byte(`{"data":[` +
		openAIItemJSON(openAIItemSpec{index: 1, vector: vecB}) + `,` +
		openAIItemJSON(openAIItemSpec{index: 0, vector: vecA}) + `]}`)
	got, err := decodeOpenAIEmbeddings(embeddingResponse(validReversed), 2)
	if err != nil {
		t.Fatalf("valid reversed error: %v", err)
	}
	assertDecodedOpenAIOrder(t, decodedOpenAIExpectation{got: got, first: vecA, second: vecB})

	cases := []invalidOpenAIEmbedding{
		{
			name: "missing index",
			body: `{"data":[{"embedding":"` + vecA + `"},` + openAIItemJSON(openAIItemSpec{index: 1, vector: vecB}) + `]}`,
		},
		{
			name: "duplicate index",
			body: `{"data":[` +
				openAIItemJSON(openAIItemSpec{index: 0, vector: vecA}) + `,` +
				openAIItemJSON(openAIItemSpec{index: 0, vector: vecB}) + `]}`,
		},
		{
			name: "bool index",
			body: `{"data":[{"index":true,"embedding":"` + vecA + `"},` + openAIItemJSON(openAIItemSpec{index: 1, vector: vecB}) + `]}`,
		},
		{
			name: "out of range",
			body: `{"data":[` +
				openAIItemJSON(openAIItemSpec{index: 2, vector: vecA}) + `,` +
				openAIItemJSON(openAIItemSpec{index: 1, vector: vecB}) + `]}`,
		},
		{
			name: "negative index",
			body: `{"data":[` +
				openAIItemJSON(openAIItemSpec{index: -1, vector: vecA}) + `,` +
				openAIItemJSON(openAIItemSpec{index: 1, vector: vecB}) + `]}`,
		},
		{
			name: "missing second item",
			body: `{"data":[` + openAIItemJSON(openAIItemSpec{index: 0, vector: vecA}) + `]}`,
		},
	}
	for _, testCase := range cases {
		if _, err := decodeOpenAIEmbeddings(embeddingResponse(testCase.body), 2); err == nil {
			t.Fatalf("expected error for %s", testCase.name)
		}
	}
}

func openAIItemJSON(spec openAIItemSpec) string {
	return fmt.Sprintf(`{"index":%d,"embedding":%q}`, spec.index, spec.vector)
}

func assertDecodedOpenAIOrder(t *testing.T, expected decodedOpenAIExpectation) {
	t.Helper()
	if len(expected.got) != 2 {
		t.Fatalf("decoded vectors = %d, want 2", len(expected.got))
	}
	if expected.got[0] != expected.first {
		t.Fatal("first decoded vector mismatch")
	}
	if expected.got[1] != expected.second {
		t.Fatal("second decoded vector mismatch")
	}
}
