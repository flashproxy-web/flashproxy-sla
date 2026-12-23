package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// down pings @everyone, degraded @here, nothing else pings. The text alone is not
// enough: a webhook post pings them only with allowed_mentions "everyone".
func TestStatusPostMentions(t *testing.T) {
	for status, want := range map[string]string{
		"down":        `{"allowed_mentions":{"parse":["everyone"]},"content":"text @everyone"}`,
		"degraded":    `{"allowed_mentions":{"parse":["everyone"]},"content":"text @here"}`,
		"operational": `{"content":"text"}`,
		"no_data":     `{"content":"text"}`,
	} {
		t.Run(status, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("body: %v", err)
				}
				got = string(b)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			postDiscord(srv.Client(), srv.URL, "text", statusMention(status))
			if got != want {
				t.Errorf("body = %s, want %s", got, want)
			}
		})
	}
}
