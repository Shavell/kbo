// Package version holds the build's version, set at link time with
// -ldflags "-X github.com/Shavell/kbo/internal/version.Version=…".
package version

import "fmt"

// Build metadata. The defaults describe a build from a working tree.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// String returns the version line of "kbo version".
func String() string {
	return fmt.Sprintf("kbo %s (commit %s, built %s)", Version, Commit, Date)
}
