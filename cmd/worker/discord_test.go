package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// down pings @everyone, degraded @here, nothing else pings, and the body that
// reaches Discord must not switch the mention off (allowed_mentions).
func TestStatusPostMentions(t *testing.T) {
	for status, want := range map[string]string{
		"down":        "text @everyone",
		"degraded":    "text @here",
		"operational": "text",
		"no_data":     "text",
	} {
		t.Run(status, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("body: %v", err)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			postDiscord(srv.Client(), srv.URL, withPing(status, "text"))
			if got := body["content"]; got != want {
				t.Errorf("content = %q, want %q", got, want)
			}
			if _, ok := body["allowed_mentions"]; ok {
				t.Error("allowed_mentions is set: check that it still lets @everyone and @here ping")
			}
		})
	}
}
