package semver

import (
	"fmt"
	"strconv"
	"strings"
)

// Version represents a parsed SemVer 2.0.0 version.
type Version struct {
	Major      uint64
	Minor      uint64
	Patch      uint64
	Prerelease string
	Metadata   string
}

// Parse parses a semantic version string (optional leading 'v').
func Parse(raw string) (Version, error) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if s == "" {
		return Version{}, fmt.Errorf("empty version")
	}
	var meta string
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		meta = s[idx+1:]
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("invalid version %q: want MAJOR.MINOR.PATCH", raw)
	}
	maj, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return Version{}, fmt.Errorf("invalid major in %q: %w", raw, err)
	}
	min, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return Version{}, fmt.Errorf("invalid minor in %q: %w", raw, err)
	}
	pat, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil {
		return Version{}, fmt.Errorf("invalid patch in %q: %w", raw, err)
	}
	return Version{
		Major:      maj,
		Minor:      min,
		Patch:      pat,
		Prerelease: pre,
		Metadata:   meta,
	}, nil
}

// String formats v as a canonical SemVer string.
func (v Version) String() string {
	out := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Prerelease != "" {
		out += "-" + v.Prerelease
	}
	if v.Metadata != "" {
		out += "+" + v.Metadata
	}
	return out
}
