//go:build dev

package slo

// DevBuild is true only in a binary built with `-tags dev` (make website-dev). It turns
// on the TEST availability rule (see availCols) and the red [DEV] mark in the site header.
// A normal build can never switch it on: there is no config or flag for it.
const DevBuild = true
