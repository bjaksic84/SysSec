// Package version holds the build metadata of the glas binary and the theme
// accent colour.
package version

import (
	"runtime"
	"runtime/debug"
)

// Accent is the theme accent colour, shown as --accent in the CSS, in the
// footer and by /version. It is a constant, not configuration, so the two
// sides of a blue/green switch differ by image and never by settings.
const Accent = "#2563eb"

// Set at build time, for example:
//
//	go build -ldflags "-X github.com/bjaksic84/glas/internal/version.Version=1.0.0"
var (
	Version   = "dev"
	Commit    = ""
	BuildDate = ""
)

const unknown = "unknown"

// Info describes the running binary.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	GoVersion string `json:"go_version"`
	Accent    string `json:"accent"`
}

// Get returns the build metadata. When no commit was set at build time, it
// uses the VCS revision that the Go toolchain embeds.
func Get() Info {
	return get(Version, Commit, BuildDate, debug.ReadBuildInfo)
}

func get(version, commit, date string, read func() (*debug.BuildInfo, bool)) Info {
	if commit == "" {
		commit = vcsCommit(read)
	}
	if commit == "" {
		commit = unknown
	}
	if date == "" {
		date = unknown
	}
	return Info{
		Version:   version,
		Commit:    commit,
		BuildDate: date,
		GoVersion: runtime.Version(),
		Accent:    Accent,
	}
}

func vcsCommit(read func() (*debug.BuildInfo, bool)) string {
	bi, ok := read()
	if !ok {
		return ""
	}
	var revision string
	var modified bool
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if revision != "" && modified {
		revision += "-dirty"
	}
	return revision
}
