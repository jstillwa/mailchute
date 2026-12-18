//go:build !devmode

package config

// IsDevBuild reports a binary built with -tags devmode. The production build
// has no dev auth code and rejects DEV_MODE outright.
const IsDevBuild = false
