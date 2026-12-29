package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newFakeTEIServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fakeTEIHandler))
	t.Cleanup(srv.Close)
	return srv
}

func fakeTEIHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/embed" {
		http.NotFound(w, r)
		return
	}
	var payload struct {
		Inputs []string `json:"inputs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	vecs := make([][]float64, len(payload.Inputs))
	for i := range vecs {
		vecs[i] = fakeTEIVector()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(vecs)
}

func fakeTEIVector() []float64 {
	vec := make([]float64, 1024)
	for i := range vec {
		vec[i] = 0.03125
	}
	return vec
}
