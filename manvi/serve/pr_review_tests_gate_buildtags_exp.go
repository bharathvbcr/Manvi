package serve

import (
	"bytes"
	"go/build/constraint"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// goFileBuilds reports whether a Go file belongs to this host's build, by its
// name and its build constraints, as go/build's MatchFile does. go/build itself
// is not used because linking it makes every start of manvi pay for its tables,
// and this gate is off by default. It does not know tool tags (goexperiment.x,
// amd64.v1): a file that needs one is left out.
func goFileBuilds(name string, content []byte) (bool, error) {
	if strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || !goFileNameBuilds(name) {
		return false, nil
	}
	goBuild, plusBuild := goConstraintLines(content)
	if goBuild != "" {
		x, err := constraint.Parse(goBuild)
		if err != nil {
			return false, err
		}
		return x.Eval(hostBuildTag), nil
	}
	for _, line := range plusBuild {
		if x, err := constraint.Parse(line); err == nil && !x.Eval(hostBuildTag) {
			return false, nil
		}
	}
	return true, nil
}

// goConstraintLines returns the //go:build line above the package clause, and
// the older +build lines, which count only when a blank line follows them.
func goConstraintLines(content []byte) (goBuild string, plusBuild []string) {
	var pending []string
	inBlock := false
	for line := range bytes.Lines(bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))) {
		text := strings.TrimSpace(string(line))
		if !inBlock {
			switch {
			case text == "":
				plusBuild, pending = append(plusBuild, pending...), nil
				continue
			case strings.HasPrefix(text, "//"):
				if goBuild == "" && constraint.IsGoBuild(text) {
					goBuild = text
				} else if constraint.IsPlusBuild(text) {
					pending = append(pending, text)
				}
				continue
			}
		}
		// Only block comments may still precede the package clause.
		for text != "" {
			if inBlock {
				_, rest, closed := strings.Cut(text, "*/")
				if !closed {
					break
				}
				inBlock, text = false, strings.TrimSpace(rest)
				continue
			}
			if strings.HasPrefix(text, "//") {
				break
			}
			if !strings.HasPrefix(text, "/*") {
				return goBuild, plusBuild
			}
			inBlock, text = true, text[2:]
		}
	}
	return goBuild, plusBuild
}

// goFileNameBuilds applies the _GOOS, _GOARCH and _GOOS_GOARCH name suffixes.
func goFileNameBuilds(name string) bool {
	name, _, _ = strings.Cut(name, ".")
	_, suffix, found := strings.Cut(name, "_")
	if !found {
		return true
	}
	parts := strings.Split(suffix, "_")
	if parts[len(parts)-1] == "test" {
		parts = parts[:len(parts)-1]
	}
	n := len(parts)
	if n >= 2 && knownGoOS(parts[n-2]) && knownGoArch(parts[n-1]) {
		return hostBuildTag(parts[n-2]) && hostBuildTag(parts[n-1])
	}
	if n >= 1 && (knownGoOS(parts[n-1]) || knownGoArch(parts[n-1])) {
		return hostBuildTag(parts[n-1])
	}
	return true
}

// hostBuildTag does not read GOOS or GOARCH: the sandboxed go test does not
// get them, so it always builds for this host.
func hostBuildTag(tag string) bool {
	goos := runtime.GOOS
	switch tag {
	case goos, runtime.GOARCH, runtime.Compiler:
		return true
	case "unix":
		return unixGoOS(goos)
	case "linux":
		return goos == "android"
	case "solaris":
		return goos == "illumos"
	case "darwin":
		return goos == "ios"
	case "cgo":
		return os.Getenv("CGO_ENABLED") != "0"
	}
	if minor, ok := strings.CutPrefix(tag, "go1."); ok {
		want, err := strconv.Atoi(minor)
		return err == nil && want >= 1 && want <= goMinorVersion()
	}
	return false
}

// goMinorVersion is 27 for go1.27.5. An unreleased toolchain satisfies any.
func goMinorVersion() int {
	rest, ok := strings.CutPrefix(runtime.Version(), "go1.")
	if !ok {
		return 1 << 30
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r < '0' || r > '9' })
	if end >= 0 {
		rest = rest[:end]
	}
	n, err := strconv.Atoi(rest)
	if err != nil {
		return 1 << 30
	}
	return n
}

func unixGoOS(s string) bool {
	switch s {
	case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "linux", "netbsd", "openbsd", "solaris":
		return true
	}
	return false
}

func knownGoOS(s string) bool {
	switch s {
	case "js", "nacl", "plan9", "wasip1", "windows", "zos":
		return true
	}
	return unixGoOS(s)
}

func knownGoArch(s string) bool {
	switch s {
	case "386", "amd64", "amd64p32", "arm", "armbe", "arm64", "arm64be", "loong64", "mips", "mipsle", "mips64", "mips64le", "mips64p32", "mips64p32le",
		"ppc", "ppc64", "ppc64le", "riscv", "riscv64", "s390", "s390x", "sparc", "sparc64", "wasm":
		return true
	}
	return false
}
