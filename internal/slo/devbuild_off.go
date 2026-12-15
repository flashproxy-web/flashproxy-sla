//go:build !dev

package slo

// DevBuild is false in a normal build: the published rule (scenario connect only).
// See devbuild_on.go.
const DevBuild = false
