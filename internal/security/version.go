package security

import (
	"runtime/debug"

	"golang.org/x/mod/semver"
)

// BuildVersion returns the canonical
// module version or seven-character VCS
// revision.
func BuildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	return ModuleBuildVersion(info)
}

func ModuleBuildVersion(info *debug.BuildInfo) string {
	if version := info.Main.Version; semver.IsValid(version) && semver.Canonical(version) == version {
		return version
	}

	revision, dirty := "", false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			dirty = setting.Value == "true"
		}
	}
	if revision == "" {
		return "unknown"
	}
	if len(revision) > 7 {
		revision = revision[:7]
	}
	if dirty {
		revision += "+"
	}
	return revision
}
