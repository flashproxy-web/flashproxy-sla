package version

import (
	"strings"
	"testing"
)

// VERSION must hold a plain semantic version: the release tag is v<VERSION>.
func TestVersionFile(t *testing.T) {
	if v := Version(); !Valid(v) {
		t.Fatalf("VERSION = %q, want MAJOR.MINOR.PATCH (optionally -prerelease)", v)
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

func TestString(t *testing.T) {
	if s := String("website"); !strings.HasPrefix(s, "website "+Version()) {
		t.Errorf("String = %q", s)
	}
}
