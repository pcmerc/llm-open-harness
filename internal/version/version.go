// Package version reports the build's version. Release builds set the
// variables with -ldflags "-X"; other builds fall back to the module and
// VCS information Go embeds.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// Set at link time by release builds.
var (
	Version = "" // e.g. v1.2.3
	Commit  = "" // full commit hash
	Date    = "" // commit time, RFC 3339
)

// Info is the resolved build information.
type Info struct {
	Version string
	Commit  string
	Date    string
	Dirty   bool
}

// Get resolves the build information.
func Get() Info {
	i := Info{Version: Version, Commit: Commit, Date: Date}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if i.Version == "" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			i.Version = bi.Main.Version
		}
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if i.Commit == "" {
					i.Commit = s.Value
				}
			case "vcs.time":
				if i.Date == "" {
					i.Date = s.Value
				}
			case "vcs.modified":
				i.Dirty = s.Value == "true" && Version == ""
			}
		}
	}
	if i.Version == "" {
		i.Version = "dev"
	}
	return i
}

// String is a one-line description, e.g.
// "v1.2.3 (commit 0123456789ab, 2026-12-14T08:00:00Z, go1.27.5 linux/amd64)".
func String() string {
	i := Get()
	commit := i.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	if commit == "" {
		commit = "unknown"
	}
	if i.Dirty && !strings.Contains(i.Version, "dirty") {
		commit += "-dirty"
	}
	date := i.Date
	if date == "" {
		date = "unknown date"
	}
	return fmt.Sprintf("%s (commit %s, %s, %s %s/%s)", i.Version, commit, date, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
