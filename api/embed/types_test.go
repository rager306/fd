package embed

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

const testInputHello = "hello"

func TestEmbeddingsRequest_Unmarshal(t *testing.T) {
	// Single string input
	json1 := `{"model":"test","input":"hello"}`
	var req1 EmbeddingsRequest
	if err := json.Unmarshal([]byte(json1), &req1); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if len(req1.Input) != 1 || req1.Input[0] != testInputHello {
		t.Errorf("unexpected: %v", req1.Input)
	}

	// Array input plus OpenAI-compatible optional metadata.
	json2 := `{"model":"test","input":["a","b","c"],"user":"caller-123","priority":"high","encoding_format":"base64"}`
	var req2 EmbeddingsRequest
	if err := json.Unmarshal([]byte(json2), &req2); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if len(req2.Input) != 3 {
		t.Errorf("expected 3, got %d", len(req2.Input))
	}
	if req2.User == nil || *req2.User != "caller-123" {
		t.Errorf("unexpected user: %v", req2.User)
	}
	if req2.Priority == nil || *req2.Priority != "high" {
		t.Errorf("unexpected priority: %v", req2.Priority)
	}
	if req2.EncodingFormat == nil || *req2.EncodingFormat != EncodingFormatBase64 {
		t.Errorf("unexpected encoding_format: %v", req2.EncodingFormat)
	}
}

func TestEmbeddingsRequestUnmarshalMatrix(t *testing.T) {
	validCases := []struct {
		name    string
		payload string
		wantNil bool
		want    []string
	}{
		{
			name:    "single_string",
			payload: `{"model":"test","input":"hello"}`,
			want:    []string{testInputHello},
		},
		{
			name:    "whitespace_padded_single_string",
			payload: `{"model":"test","input":  "hello"  }`,
			want:    []string{testInputHello},
		},
		{
			name:    "string_array",
			payload: `{"model":"test","input":["a","b"]}`,
			want:    []string{"a", "b"},
		},
		{
			name:    "empty_string",
			payload: `{"model":"test","input":""}`,
			want:    []string{""},
		},
		{
			name:    "empty_array",
			payload: `{"model":"test","input":[]}`,
			want:    []string{},
		},
		{
			name:    "json_null",
			payload: `{"model":"test","input":null}`,
			wantNil: true,
		},
		{
			name:    "whitespace_padded_json_null",
			payload: `{"model":"test","input":  null  }`,
			wantNil: true,
		},
		{
			name:    "literal_null_string",
			payload: `{"model":"test","input":"  null  "}`,
			want:    []string{"  null  "},
		},
		{
			name:    "absent_input_field",
			payload: `{"model":"test"}`,
			wantNil: true,
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			var req EmbeddingsRequest
			if err := json.Unmarshal([]byte(tc.payload), &req); err != nil {
				t.Fatalf("Unmarshal(%s) error = %v, want nil", tc.payload, err)
			}
			if tc.wantNil {
				if req.Input != nil {
					t.Fatalf("req.Input = %#v, want nil", req.Input)
				}
				return
			}
			if req.Input == nil {
				t.Fatalf("req.Input = nil, want %#v", tc.want)
			}
			if !slices.Equal(req.Input, tc.want) {
				t.Fatalf("req.Input = %#v, want %#v", req.Input, tc.want)
			}
		})
	}

	invalidCases := []struct {
		name      string
		payload   string
		wantValue string
	}{
		{
			name:      "number_input",
			payload:   `{"model":"test","input":123}`,
			wantValue: "number",
		},
		{
			name:      "array_with_number_element",
			payload:   `{"model":"test","input":[123]}`,
			wantValue: "number",
		},
		{
			name:      "object_input",
			payload:   `{"model":"test","input":{}}`,
			wantValue: "object",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			var req EmbeddingsRequest
			err := json.Unmarshal([]byte(tc.payload), &req)
			if err == nil {
				t.Fatalf("Unmarshal(%s) error = nil, want UnmarshalTypeError", tc.payload)
			}
			var typeErr *json.UnmarshalTypeError
			if !errors.As(err, &typeErr) {
				t.Fatalf("Unmarshal(%s) error = %T (%v), want *json.UnmarshalTypeError", tc.payload, err, err)
			}
			if typeErr.Value != tc.wantValue {
				t.Fatalf("UnmarshalTypeError.Value = %q, want %q", typeErr.Value, tc.wantValue)
			}
		})
	}
}

func TestEmbeddingsRequestUnmarshalResetsInputOnReuse(t *testing.T) {
	payloads := []struct {
		name    string
		payload string
	}{
		{name: "absent_field", payload: `{"model":"test"}`},
		{name: "json_null", payload: `{"model":"test","input":null}`},
		{name: "whitespace_json_null", payload: `{"model":"test","input":  null  }`},
	}

	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			req := EmbeddingsRequest{Input: []string{"stale"}}
			if err := json.Unmarshal([]byte(tc.payload), &req); err != nil {
				t.Fatalf("Unmarshal(%s) error = %v", tc.payload, err)
			}
			if req.Input != nil {
				t.Fatalf("reused req.Input = %#v, want nil", req.Input)
			}
		})
	}
}

func TestEmbeddingsResponse_Marshal(t *testing.T) {
	resp := EmbeddingsResponse{
		Object: "list",
		Data: []EmbeddingObj{
			{Object: "embedding", Embedding: []float32{0.1, -0.2}, Index: 0},
		},
		Model: "test",
		Usage: Usage{PromptTokens: 10, TotalTokens: 10},
	}

	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var back EmbeddingsResponse
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	if back.Object != "list" {
		t.Errorf("expected object=list, got %s", back.Object)
	}
	if len(back.Data) != 1 {
		t.Errorf("expected 1 embedding, got %d", len(back.Data))
	}
	if back.Data[0].Index != 0 {
		t.Errorf("expected index=0, got %d", back.Data[0].Index)
	}
}

func TestEmbeddingObjSetters(t *testing.T) {
	obj := EmbeddingObj{}
	vec := []float32{1, 2, 3}
	obj.SetVector(vec)
	gotVec, ok := obj.Embedding.([]float32)
	if !ok {
		t.Fatalf("Embedding type = %T, want []float32", obj.Embedding)
	}
	if len(gotVec) != len(vec) || gotVec[2] != vec[2] {
		t.Fatalf("Embedding vector = %#v, want %#v", gotVec, vec)
	}

	obj.SetBase64("AAAA")
	gotString, ok := obj.Embedding.(string)
	if !ok {
		t.Fatalf("Embedding type = %T, want string", obj.Embedding)
	}
	if gotString != "AAAA" {
		t.Fatalf("Embedding base64 = %q, want AAAA", gotString)
	}
}

func BenchmarkEmbeddingsRequestUnmarshalSingle(b *testing.B) {
	payload := []byte(`{"model":"deepvk/USER-bge-m3","input":"What are the procurement requirements under Federal Law 44-FZ?"}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var req EmbeddingsRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			b.Fatal(err)
		}
		if len(req.Input) != 1 {
			b.Fatalf("len(Input) = %d, want 1", len(req.Input))
		}
	}
}

func BenchmarkEmbeddingsRequestUnmarshalSingleWhitespace(b *testing.B) {
	payload := []byte(`{"model":"deepvk/USER-bge-m3","input":  "What are the procurement requirements under Federal Law 44-FZ?"  }`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var req EmbeddingsRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			b.Fatal(err)
		}
		if len(req.Input) != 1 {
			b.Fatalf("len(Input) = %d, want 1", len(req.Input))
		}
	}
}

func BenchmarkEmbeddingsRequestUnmarshalArray(b *testing.B) {
	payload := []byte(`{"model":"deepvk/USER-bge-m3","input":["first clause","second clause","third clause","fourth clause"]}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var req EmbeddingsRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			b.Fatal(err)
		}
		if len(req.Input) != 4 {
			b.Fatalf("len(Input) = %d, want 4", len(req.Input))
		}
	}
}
