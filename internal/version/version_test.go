package version

import (
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	for _, c := range []struct{ set, stamped, want string }{
		{"1.0.5", "v9.9.9", "1.0.5"}, // the build flag wins
		{" 1.0.5\n", "", "1.0.5"},
		{"", "v1.0.5", "1.0.5"}, // Go's tag-stamped module version
		{"", "(devel)", Unknown},
		{"", "", Unknown},
	} {
		if got := resolve(c.set, c.stamped); got != c.want {
			t.Errorf("resolve(%q, %q) = %q, want %q", c.set, c.stamped, got, c.want)
		}
	}
}

func TestValid(t *testing.T) {
	for v, want := range map[string]bool{
		"1.0.0": true, "0.9.12": true, "1.1.0-rc.1": true,
		"v1.0.0": false, "1.0": false, "01.0.0": false, "1.0.0 ": false, "": false,
	} {
		if got := Valid(v); got != want {
			t.Errorf("Valid(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestIsRelease(t *testing.T) {
	for v, want := range map[string]bool{
		"1.0.5": true, "1.1.0-rc.1": true, "2.0.0-beta.2": true,
		"1.0.5-3-gabc1234":                          false, // git describe, untagged commit
		"1.0.5-3-gabc1234-dirty":                    false,
		"1.0.5-dirty":                               false, // tagged commit, modified tree
		"1.0.6-0.20261216120000-abcdef123456":       false, // Go pseudo-version
		"1.0.6-0.20261216120000-abcdef123456+dirty": false,
		"0.0.0-abcdef123456":                        false, // deploy/version.sh, no tag
		"0.0.0-abcdef123456-dirty":                  false,
		"0.0.0-20261216120000-abcdef123456":         false, // Go pseudo-version, no tag
		Unknown:                                     false,
		"v1.0.5":                                    false,
		"":                                          false,
	} {
		if got := IsRelease(v); got != want {
			t.Errorf("IsRelease(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestString(t *testing.T) {
	if s := String("website"); !strings.HasPrefix(s, "website "+Version()) {
		t.Errorf("String = %q", s)
	}
}

func TestSourceURL(t *testing.T) {
	const repo = "https://github.com/flashproxy-web/flashproxy-sla"
	saved := version
	defer func() { version = saved }()

	version = "1.0.5"
	if got := SourceURL(); got != repo+"/releases/tag/v1.0.5" {
		t.Errorf("release: SourceURL = %q", got)
	}
	version = "1.0.5-3-gabc1234"
	if got := SourceURL(); !strings.HasPrefix(got, repo) || strings.Contains(got, "/releases/") {
		t.Errorf("untagged: SourceURL = %q, want the commit or the repo", got)
	}
}
