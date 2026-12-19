// Package execfile answers whether a file is one this platform would run.
//
// Unix marks a runnable file with its mode's execute bits. Windows has none:
// Go reports every file there as 0666 or 0444, so a bit test refuses every
// binary, and what makes a file runnable is its extension, from PATHEXT.
package execfile

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// defaultPathExt is what cmd.exe assumes when PATHEXT is unset.
const defaultPathExt = ".COM;.EXE;.BAT;.CMD"

// Runnable reports whether info, which describes path, is a regular file this
// platform would run: one with an execute bit on Unix, one with a PATHEXT
// extension on Windows. A nil info, a directory or any other non-regular file
// is not runnable.
func Runnable(path string, info fs.FileInfo) bool {
	return runnableOn(runtime.GOOS, os.Getenv("PATHEXT"), path, info)
}

// Extensions are the extensions Windows runs a file by, in PATHEXT order,
// lower-cased with their dot. Empty off Windows.
func Extensions() []string {
	return extensionsOn(runtime.GOOS, os.Getenv("PATHEXT"))
}

// HasExecutableExtension reports whether path ends in one of Extensions.
// Always false off Windows.
func HasExecutableExtension(path string) bool {
	return slices.Contains(Extensions(), strings.ToLower(filepath.Ext(path)))
}

func runnableOn(goos, pathext, path string, info fs.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() {
		return false
	}
	if goos == "windows" {
		return slices.Contains(extensionsOn(goos, pathext), strings.ToLower(filepath.Ext(path)))
	}
	return info.Mode().Perm()&0o111 != 0
}

func extensionsOn(goos, pathext string) []string {
	if goos != "windows" {
		return nil
	}
	if pathext == "" {
		pathext = defaultPathExt
	}
	var exts []string
	for _, ext := range strings.Split(pathext, ";") {
		if ext = strings.ToLower(strings.TrimSpace(ext)); ext != "" {
			exts = append(exts, ext)
		}
	}
	return exts
}
