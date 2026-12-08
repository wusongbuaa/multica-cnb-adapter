// Package version carries the build version, set at link time by GoReleaser.
package version

// Version is overridden with -ldflags "-X .../internal/version.Version=v1.2.3".
var Version = "dev"

// UserAgent identifies the adapter on outbound requests.
func UserAgent() string { return "multica-cnb-adapter/" + Version }
