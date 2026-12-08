// Package version is the release version of every binary in this repo.
//
// The version is the VERSION file at the repo root, embedded at build time, so a
// plain `go build`, `make` and the Docker build all carry it with no flags. It
// is bumped by hand in the commit a release is tagged from (tag v<VERSION>, see
// "Releasing" in README.md). The git revision comes from the build info Go
// stamps into the binary; it is empty when Go could not stamp it (a build from a
// worktree, or with -buildvcs=false).
package version

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"runtime/debug"
	"strings"

	flashproxystatus "github.com/flashproxy/flashproxy-status"
)

// semverRe is MAJOR.MINOR.PATCH with an optional pre-release (1.1.0-rc.1).
var semverRe = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z.-]+)?$`)

// Version is the release version, for example "1.0.0".
func Version() string { return strings.TrimSpace(flashproxystatus.VersionFile) }

// Valid reports whether v is a version VERSION may hold.
func Valid(v string) bool { return semverRe.MatchString(v) }

// Revision is the git commit the binary was built from (12 characters) with
// "-dirty" when the tree had uncommitted changes; "" when unknown.
func Revision() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev string
	var dirty bool
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if rev != "" && dirty {
		rev += "-dirty"
	}
	return rev
}

// String is what -version prints and what the binaries log at startup:
// "website 1.0.0 (abc123def456)", or without the parenthesis when the revision
// is unknown.
func String(binary string) string {
	s := fmt.Sprintf("%s %s", binary, Version())
	if r := Revision(); r != "" {
		s += " (" + r + ")"
	}
	return s
}

// Flag registers -version on the default flag set. After flag.Parse, a main
// calls Exit with the result: it prints String(binary) and exits when set.
func Flag() *bool { return flag.Bool("version", false, "print the version and exit") }

// Exit prints String(binary) to stdout and exits 0 when show is set.
func Exit(binary string, show bool) {
	if show {
		fmt.Println(String(binary))
		os.Exit(0)
	}
}
