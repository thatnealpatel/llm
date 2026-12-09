package security

import (
	"runtime/debug"
	"testing"
)

func TestBuildVersionInfo(t *testing.T) {
	tests := []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{
			name: "TaggedModule",
			info: &debug.BuildInfo{Main: debug.Module{Version: "v0.0.8"}},
			want: "v0.0.8",
		},
		{
			name: "TaggedModulePrecedesVCS",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.0.8"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "v0.0.8",
		},
		{
			name: "DevelopmentFallsBackToVCS",
			info: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "0123456+",
		},
		{
			name: "AbsentVersionFallsBackToVCS",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "7654321"}},
			},
			want: "7654321",
		},
		{
			name: "NoncanonicalVersionFallsBackToVCS",
			info: &debug.BuildInfo{
				Main:     debug.Module{Version: "v0.8"},
				Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abcdef0123456789"}},
			},
			want: "abcdef0",
		},
		{
			name: "Unknown",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{{Key: "vcs.modified", Value: "true"}},
			},
			want: "unknown",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ModuleBuildVersion(test.info); got != test.want {
				t.Errorf("ModuleBuildVersion() = %q, want %q", got, test.want)
			}
		})
	}
}
