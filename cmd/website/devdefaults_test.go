package main

import (
	"testing"

	"github.com/flashproxy/flashproxy-status/internal/slo"
)

// A dev build must never default to the published site's pages or config.
func TestDefaultsFollowBuild(t *testing.T) {
	web, cfg := "web", "config/website.json"
	if slo.DevBuild {
		web, cfg = "web-dev", "config/website-dev.json"
	}
	if got := defaultWebDir(); got != web {
		t.Errorf("defaultWebDir() = %q, want %q", got, web)
	}
	if got := defaultConfigPath(); got != cfg {
		t.Errorf("defaultConfigPath() = %q, want %q", got, cfg)
	}
}
