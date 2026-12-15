package semver

import "strings"

// Compare returns -1 if a < b, 0 if a == b, and +1 if a > b according to
// SemVer 2.0.0 precedence rules.
func Compare(a, b Version) int {
	if a.Major != b.Major {
		return cmpUint64(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpUint64(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpUint64(a.Patch, b.Patch)
	}
	if a.Prerelease == b.Prerelease {
		return 0
	}
	if a.Prerelease == "" {
		return 1
	}
	if b.Prerelease == "" {
		return -1
	}
	return comparePrerelease(a.Prerelease, b.Prerelease)
}

func comparePrerelease(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	limit := len(pa)
	if len(pb) < limit {
		limit = len(pb)
	}
	for i := 0; i < limit; i++ {
		if pa[i] == pb[i] {
			continue
		}
		// BUG: lexicographical comparison fails for numeric identifiers
		// (e.g., "2" > "10") and numeric vs non-numeric ordering.
		if pa[i] < pb[i] {
			return -1
		}
		return 1
	}
	if len(pa) < len(pb) {
		return -1
	}
	if len(pa) > len(pb) {
		return 1
	}
	return 0
}

func cmpUint64(a, b uint64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
