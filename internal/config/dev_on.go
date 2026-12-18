//go:build devmode

package config

// IsDevBuild reports a binary built with -tags devmode. Such a build refuses
// ENV=production.
const IsDevBuild = true
