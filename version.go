// Package flashproxystatus exists only to embed the VERSION file, which must sit
// in (or below) the directory of the package that embeds it. Use
// internal/version, not this package.
package flashproxystatus

import _ "embed"

// VersionFile is the content of VERSION: the release version, for example "1.0.0".
//
//go:embed VERSION
var VersionFile string
