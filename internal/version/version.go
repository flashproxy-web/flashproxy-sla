// Package version is the release version of every binary in this repo.
//
// The version is not kept in a file: the build sets it, from the git tag, with
//
//	-ldflags "-X github.com/flashproxy/flashproxy-status/internal/version.version=<v>"
//
// Every build path does this (Makefile, deploy/build-deb.sh, the Dockerfile, the
// GitHub workflows), and all of them take <v> from deploy/version.sh: the tag
// without its "v" on a tagged commit ("1.0.5"), `git describe` otherwise
// ("1.0.5-3-gabc1234[-dirty]"). A release is cut by pushing a tag v<semver>;
// .github/workflows/release.yml builds the packages with that version.
//
// A plain `go build` without the flag falls back to the module version Go
// stamps from the tag (Go 1.24+), then to Unknown. The git revision comes from
// the build info Go stamps into the binary; it is empty when Go could not stamp
// it (no .git, or -buildvcs=false).
package version

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
)

// version is set at build time with -ldflags -X (see the package comment).
var version string

// Unknown is the version of a build that was given none and could not find one.
const Unknown = "0.0.0-dev"

// semverRe is MAJOR.MINOR.PATCH with an optional pre-release (1.1.0-rc.1).
var semverRe = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z.-]+)?$`)

// untaggedRe matches what a build of an untagged or modified tree carries:
// git describe's "-<n>-g<sha>" and "-dirty", deploy/version.sh's no-tag
// "0.0.0-<sha12>", and Go's pseudo-versions "-0.<yyyymmddhhmmss>-<sha12>"
// (after a tag) and "0.0.0-<yyyymmddhhmmss>-<sha12>" (no tag).
var untaggedRe = regexp.MustCompile(`(-\d+-g[0-9a-f]{4,}(-dirty)?|-dirty|[-.]\d{14}-[0-9a-f]{12}|^0\.0\.0-[0-9a-f]{7,})$`)

// Version is the version the binary was built as, for example "1.0.5".
func Version() string { return resolve(version, mainVersion()) }

// resolve picks the build-set version, else Go's stamped module version, else Unknown.
func resolve(set, stamped string) string {
	if v := strings.TrimSpace(set); v != "" {
		return v
	}
	if v := strings.TrimPrefix(stamped, "v"); v != "" && v != "(devel)" {
		return v
	}
	return Unknown
}

func mainVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return ""
}

// Valid reports whether v is a version a release tag (v<version>) may carry.
func Valid(v string) bool { return semverRe.MatchString(v) }

// IsRelease reports whether v names a tagged release: a valid version that is
// not a describe/pseudo version of an untagged or dirty tree and not Unknown.
func IsRelease(v string) bool {
	return Valid(v) && !untaggedRe.MatchString(v) && v != Unknown
}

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

// SourceURL is the public source of this build: its GitHub release for a
// release, else its commit, else the repository.
func SourceURL() string {
	const repo = "https://github.com/flashproxy-web/flashproxy-sla"
	if v := Version(); IsRelease(v) {
		return repo + "/releases/tag/v" + v
	}
	if r := strings.TrimSuffix(Revision(), "-dirty"); r != "" {
		return repo + "/commit/" + r
	}
	return repo
}

// String is what -version prints and what the binaries log at startup:
// "website 1.0.5 (abc123def456)", or without the parenthesis when the revision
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
