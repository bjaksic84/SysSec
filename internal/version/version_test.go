package version

import (
	"regexp"
	"runtime/debug"
	"testing"
)

func buildInfo(settings ...string) func() (*debug.BuildInfo, bool) {
	return func() (*debug.BuildInfo, bool) {
		bi := &debug.BuildInfo{}
		for i := 0; i+1 < len(settings); i += 2 {
			bi.Settings = append(bi.Settings, debug.BuildSetting{Key: settings[i], Value: settings[i+1]})
		}
		return bi, true
	}
}

func noBuildInfo() (*debug.BuildInfo, bool) { return nil, false }

func TestGet(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                  string
		version, commit, date string
		read                  func() (*debug.BuildInfo, bool)
		wantCommit, wantDate  string
	}{
		{
			name:    "build flags win over VCS data",
			version: "1.2.3", commit: "abc123", date: "2026-11-04T10:00:00Z",
			read:       buildInfo("vcs.revision", "ffffffffffffffffffff"),
			wantCommit: "abc123", wantDate: "2026-11-04T10:00:00Z",
		},
		{
			name:       "commit falls back to the embedded VCS revision",
			version:    "dev",
			read:       buildInfo("vcs.revision", "0123456789abcdef0123", "vcs.modified", "false"),
			wantCommit: "0123456789ab", wantDate: "unknown",
		},
		{
			name:       "a modified work tree is marked dirty",
			version:    "dev",
			read:       buildInfo("vcs.revision", "0123456789abcdef0123", "vcs.modified", "true"),
			wantCommit: "0123456789ab-dirty", wantDate: "unknown",
		},
		{
			name:       "nothing known",
			version:    "dev",
			read:       noBuildInfo,
			wantCommit: "unknown", wantDate: "unknown",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := get(tt.version, tt.commit, tt.date, tt.read)
			if got.Version != tt.version || got.Commit != tt.wantCommit || got.BuildDate != tt.wantDate {
				t.Errorf("get() = %+v, want version %q, commit %q, date %q", got, tt.version, tt.wantCommit, tt.wantDate)
			}
			if got.Accent != Accent {
				t.Errorf("Accent = %q, want %q", got.Accent, Accent)
			}
			if got.GoVersion == "" {
				t.Error("GoVersion is empty")
			}
		})
	}
}

func TestAccentIsAHexColour(t *testing.T) {
	t.Parallel()
	if !regexp.MustCompile(`^#[0-9a-f]{6}$`).MatchString(Accent) {
		t.Errorf("Accent = %q, want a lower-case #rrggbb colour", Accent)
	}
}
