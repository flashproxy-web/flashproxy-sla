package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Only a transition to down pings, and the body that reaches Discord must not
// switch the mention off (allowed_mentions).
func TestDownPostPingsEveryone(t *testing.T) {
	for _, status := range []string{"down", "degraded", "operational", "no_data"} {
		t.Run(status, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("body: %v", err)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			postDiscord(srv.Client(), srv.URL, pingOnDown(status, "text"))
			content, _ := body["content"].(string)
			if !strings.HasPrefix(content, "text") {
				t.Fatalf("content = %q", content)
			}
			if got, want := strings.Contains(content, "@everyone"), status == "down"; got != want {
				t.Errorf("content %q: pings = %v, want %v", content, got, want)
			}
			if _, ok := body["allowed_mentions"]; ok {
				t.Error("allowed_mentions is set: check that it still lets @everyone ping")
			}
		})
	}
}
