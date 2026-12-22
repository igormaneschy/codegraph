package buildinfo

import "runtime/debug"

// Info is the build identity embedded by the Go toolchain (module, Go version,
// VCS revision/time/modified). Available is false when build info is absent.
type Info struct {
	Available     bool
	Module        string
	ModuleVersion string
	GoVersion     string
	Revision      string
	Time          string
	Modified      bool
}

// FromBuildInfo converts debug.BuildInfo (nil safe) into Info.
func FromBuildInfo(bi *debug.BuildInfo) Info {
	if bi == nil {
		return Info{}
	}
	out := Info{
		Available:     true,
		Module:        bi.Main.Path,
		ModuleVersion: bi.Main.Version,
		GoVersion:     bi.GoVersion,
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			out.Revision = s.Value
		case "vcs.time":
			out.Time = s.Value
		case "vcs.modified":
			out.Modified = s.Value == "true"
		}
	}
	if len(out.Revision) > 12 {
		out.Revision = out.Revision[:12]
	}
	return out
}

// Read returns this binary's build info, or an unavailable Info when the
// toolchain did not embed it.
func Read() Info {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return Info{}
	}
	return FromBuildInfo(bi)
}

// Version is the compact build identity shown by MCP serverInfo.version and
// status: vcs revision (+ -dirty), else module version, else "unknown".
func (i Info) Version() string {
	if i.Revision != "" {
		v := i.Revision
		if i.Modified {
			v += "-dirty"
		}
		return v
	}
	if i.ModuleVersion != "" && i.ModuleVersion != "(devel)" {
		return i.ModuleVersion
	}
	return "unknown"
}

// Version returns the running binary's compact build identity with a sane
// fallback when build info is absent.
func Version() string { return Read().Version() }

// IdentityLine renders one status line with the real build identity.
func (i Info) IdentityLine() string {
	if !i.Available {
		return "build=unknown"
	}
	line := "build=" + i.Version()
	if i.Module != "" {
		line += " module=" + i.Module
	}
	if i.GoVersion != "" {
		line += " go=" + i.GoVersion
	}
	return line
}
