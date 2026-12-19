// Package winpath centralizes cross-platform Windows path-alias validation,
// extended-length path normalization, case-folded path overlap checks, and
// OS-aware NTFS reparse-point (junction) resolution so every Manvi security
// boundary enforces the same rules on Windows, macOS, and Linux.
package winpath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf16"
)

const (
	// ioReparseTagMountPoint is Windows' IO_REPARSE_TAG_MOUNT_POINT (NTFS
	// directory junctions and volume mount points).
	ioReparseTagMountPoint uint32 = 0xA0000003
	// ioReparseTagSymlink is Windows' IO_REPARSE_TAG_SYMLINK.
	ioReparseTagSymlink uint32 = 0xA000000C

	maxSettleIterations = 16
	maxLinkDepth        = 40
)

var (
	// ErrUnresolvableReparsePoint is returned when an os.ModeIrregular entry
	// (such as an unknown or unreadable Windows reparse point) cannot be
	// resolved. Callers must fail closed when this error is returned.
	ErrUnresolvableReparsePoint = errors.New("winpath: unresolvable reparse point")

	// Package hooks for deterministic cross-platform unit tests.
	lstatFunc           = os.Lstat
	readlinkFunc        = os.Readlink
	reparseResolverFunc = resolveReparsePointOS
)

// IsDrivePrefix reports whether component is a bare 2-character ASCII Windows
// drive prefix such as "C:" or "d:".
func IsDrivePrefix(component string) bool {
	return len(component) == 2 && isASCIILetter(component[0]) && component[1] == ':'
}

// SplitDrivePrefix extracts a leading ASCII Windows drive prefix ("C:", "d:")
// from p, returning the drive letter, the remainder after ":", and true.
func SplitDrivePrefix(p string) (byte, string, bool) {
	if len(p) >= 2 && isASCIILetter(p[0]) && p[1] == ':' {
		return p[0], p[2:], true
	}
	return 0, p, false
}

// IsDriveRelative reports whether p is a Windows drive-relative path such as
// "C:foo", "c:sub\\bar", or bare "C:" (a drive prefix not followed by a path
// separator). It works identically on every OS without depending on
// filepath.VolumeName.
func IsDriveRelative(p string) bool {
	_, rest, ok := SplitDrivePrefix(p)
	if !ok {
		return false
	}
	return rest == "" || (rest[0] != '/' && rest[0] != '\\')
}

// IsReservedDeviceName reports whether a single path component names a Windows
// reserved DOS device (CON, PRN, AUX, NUL, COM1-COM9, LPT1-LPT9),
// case-insensitively, ignoring extensions (e.g. "CON.txt"), alternate data
// streams (e.g. "NUL::$DATA"), and trailing dots or spaces.
func IsReservedDeviceName(component string) bool {
	base := StripADSAndTrailing(component)
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	base = strings.TrimRight(base, " ")
	if len(base) < 3 || len(base) > 4 {
		return false
	}
	upper := strings.ToUpper(base)
	switch upper {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) {
		d := upper[3]
		return d >= '1' && d <= '9'
	}
	return false
}

// StripADSAndTrailing strips any NTFS Alternate Data Stream suffix (from the
// first ':' onward) and any trailing dots or ASCII spaces from a single path
// component.
func StripADSAndTrailing(component string) string {
	s := component
	if colon := strings.IndexByte(s, ':'); colon >= 0 {
		s = s[:colon]
	}
	return strings.TrimRight(s, ". ")
}

// ValidateComponent reports an error if a single non-empty path component
// uses Windows path-aliasing forms: trailing dots, trailing spaces/whitespace,
// colons (NTFS Alternate Data Streams), or Windows reserved device names.
// "." and ".." are navigation components and are not rejected here.
func ValidateComponent(component string) error {
	if component == "" || component == "." || component == ".." {
		return nil
	}
	if strings.ContainsRune(component, ':') {
		return fmt.Errorf("winpath: component %q contains a colon (alternate data stream)", component)
	}
	if strings.HasSuffix(component, ".") {
		return fmt.Errorf("winpath: component %q has a trailing dot", component)
	}
	if strings.TrimRightFunc(component, unicode.IsSpace) != component {
		return fmt.Errorf("winpath: component %q has trailing whitespace", component)
	}
	if IsReservedDeviceName(component) {
		return fmt.Errorf("winpath: component %q is a reserved Windows device name", component)
	}
	return nil
}

// UnwrapAndSettle iteratively trims outer whitespace, strips trailing slashes
// and backslashes (preserving a bare root "/" or "\"), and unwraps matched
// surrounding double quotes until the string reaches a fixed point.
func UnwrapAndSettle(raw string) string {
	cur := raw
	for range maxSettleIterations {
		next := strings.TrimSpace(cur)
		if len(next) > 1 {
			trimmed := strings.TrimRight(next, `/\`)
			if trimmed != "" {
				next = trimmed
			}
		}
		if len(next) >= 2 && next[0] == '"' && next[len(next)-1] == '"' {
			next = next[1 : len(next)-1]
		}
		if next == cur {
			return next
		}
		cur = next
	}
	return cur
}

// HasUnsafePath reports whether raw (either directly or at any stage of quote
// unwrapping and trailing-slash stripping) contains a Windows path-aliasing
// hazard: a drive-relative path, trailing dot, trailing whitespace, colon/ADS
// on a non-drive component, or a Windows reserved device name.
func HasUnsafePath(raw string) bool {
	if raw == "" {
		return false
	}
	cur := raw
	for range maxSettleIterations {
		if hasUnsafeComponents(cur) {
			return true
		}
		next := strings.TrimSpace(cur)
		if len(next) > 1 {
			trimmed := strings.TrimRight(next, `/\`)
			if trimmed != "" {
				next = trimmed
			}
		}
		if len(next) >= 2 && next[0] == '"' && next[len(next)-1] == '"' {
			next = next[1 : len(next)-1]
		}
		if next == cur {
			return false
		}
		cur = next
	}
	// Did not converge within bound: fail closed.
	return true
}

func hasUnsafeComponents(p string) bool {
	if IsDriveRelative(p) {
		return true
	}
	normalized := strings.ReplaceAll(p, `\`, "/")
	parts := strings.Split(normalized, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			continue
		}
		if i == 0 && len(parts) > 1 && IsDrivePrefix(part) {
			continue
		}
		if ValidateComponent(part) != nil {
			return true
		}
	}
	return false
}

// StripExtendedLengthPrefix strips Windows extended-length and NT object
// manager prefixes (`\\?\`, `//?/`, `\??\`) from p. Extended-length UNC paths
// (`\\?\UNC\server\share`, `//?/UNC/server/share`) are rewritten to standard
// UNC prefixes (`\\server\share`, `//server/share`).
func StripExtendedLengthPrefix(p string) string {
	trimmed := strings.TrimSpace(p)
	for _, uncPrefix := range []string{`\\?\UNC\`, `\\?\unc\`, `//?/UNC/`, `//?/unc/`, `\??\UNC\`, `\??\unc\`} {
		if len(trimmed) > len(uncPrefix) && strings.EqualFold(trimmed[:len(uncPrefix)], uncPrefix) {
			if strings.HasPrefix(uncPrefix, "//") {
				return "//" + trimmed[len(uncPrefix):]
			}
			return `\\` + trimmed[len(uncPrefix):]
		}
	}
	for _, prefix := range []string{`\\?\`, `//?/`, `\??\`} {
		if strings.HasPrefix(trimmed, prefix) {
			rest := trimmed[len(prefix):]
			if _, _, ok := SplitDrivePrefix(rest); ok {
				return rest
			}
		}
	}
	return trimmed
}

// FoldPathOverlap reports whether two cleaned, slash-separated relative paths
// refer to the same path or have an ancestor/descendant relationship under
// Unicode simple case folding (strings.EqualFold).
func FoldPathOverlap(a, b string) bool {
	if a == "." || b == "." {
		return true
	}
	partsA := strings.Split(a, "/")
	partsB := strings.Split(b, "/")
	n := len(partsA)
	if len(partsB) < n {
		n = len(partsB)
	}
	for i := range n {
		if !strings.EqualFold(partsA[i], partsB[i]) {
			return false
		}
	}
	return true
}

// ResolveReparsePoint resolves a Windows reparse point (such as an NTFS
// directory junction with IO_REPARSE_TAG_MOUNT_POINT) to its target path.
// On non-Windows platforms, or when the reparse point cannot be resolved, it
// fails closed by returning an error wrapping ErrUnresolvableReparsePoint.
func ResolveReparsePoint(path string) (string, error) {
	return reparseResolverFunc(path)
}

// ResolvePath resolves symlinks and Windows NTFS reparse points (junctions)
// along an existing path. Unlike filepath.EvalSymlinks on Go 1.23+, it
// resolves IO_REPARSE_TAG_MOUNT_POINT junctions via ResolveReparsePoint and
// fails closed with ErrUnresolvableReparsePoint when an os.ModeIrregular entry
// cannot be resolved.
func ResolvePath(path string) (string, error) {
	if path == "" {
		return "", os.ErrNotExist
	}
	absPath := path
	if !filepath.IsAbs(absPath) {
		var err error
		absPath, err = filepath.Abs(absPath)
		if err != nil {
			return "", err
		}
	}
	resolved, queue := splitAbsPath(absPath)
	links := 0
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, comp)
		info, err := lstatFunc(next)
		if err != nil {
			return "", err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			links++
			if links > maxLinkDepth {
				return "", fmt.Errorf("winpath: resolving %s: more than %d links", path, maxLinkDepth)
			}
			target, err := readlinkFunc(next)
			if err != nil {
				return "", err
			}
			resolved, queue = applyLinkTarget(resolved, target, queue)
		case info.Mode()&os.ModeIrregular != 0:
			links++
			if links > maxLinkDepth {
				return "", fmt.Errorf("winpath: resolving %s: more than %d links", path, maxLinkDepth)
			}
			target, err := ResolveReparsePoint(next)
			if err != nil {
				return "", fmt.Errorf("%w: %s: %w", ErrUnresolvableReparsePoint, next, err)
			}
			resolved, queue = applyLinkTarget(resolved, target, queue)
		default:
			resolved = next
		}
	}
	return resolved, nil
}

func splitAbsPath(p string) (string, []string) {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	root := vol
	for len(rest) > 0 && os.IsPathSeparator(rest[0]) {
		if len(root) == len(vol) {
			root += string(filepath.Separator)
		}
		rest = rest[1:]
	}
	if root == "" {
		root = string(filepath.Separator)
	}
	return root, splitPathParts(rest)
}

func splitPathParts(p string) []string {
	var parts []string
	start := 0
	for i := range len(p) {
		if p[i] == '/' || p[i] == '\\' {
			if i > start {
				parts = append(parts, p[start:i])
			}
			start = i + 1
		}
	}
	if start < len(p) {
		parts = append(parts, p[start:])
	}
	return parts
}

func applyLinkTarget(resolved, target string, queue []string) (string, []string) {
	if filepath.IsAbs(target) || (len(target) > 0 && os.IsPathSeparator(target[0])) {
		newRoot, tail := splitAbsPath(target)
		return newRoot, append(tail, queue...)
	}
	return resolved, append(splitPathParts(target), queue...)
}

// parseReparseDataBuffer decodes a raw Windows REPARSE_DATA_BUFFER returned by
// FSCTL_GET_REPARSE_POINT for IO_REPARSE_TAG_MOUNT_POINT and
// IO_REPARSE_TAG_SYMLINK entries. Unknown tags fail closed with
// ErrUnresolvableReparsePoint.
func parseReparseDataBuffer(buf []byte) (string, error) {
	if len(buf) < 16 {
		return "", fmt.Errorf("%w: reparse buffer too short (%d bytes)", ErrUnresolvableReparsePoint, len(buf))
	}
	tag := binary.LittleEndian.Uint32(buf[0:4])
	var pathBufOffset int
	switch tag {
	case ioReparseTagMountPoint:
		pathBufOffset = 16
	case ioReparseTagSymlink:
		pathBufOffset = 20
	default:
		return "", fmt.Errorf("%w: unsupported reparse tag 0x%08x", ErrUnresolvableReparsePoint, tag)
	}
	if len(buf) < pathBufOffset {
		return "", fmt.Errorf("%w: truncated reparse header (%d bytes)", ErrUnresolvableReparsePoint, len(buf))
	}
	subOffset := int(binary.LittleEndian.Uint16(buf[8:10]))
	subLen := int(binary.LittleEndian.Uint16(buf[10:12]))
	start := pathBufOffset + subOffset
	end := start + subLen
	if subLen == 0 || subLen%2 != 0 || start < pathBufOffset || end > len(buf) {
		return "", fmt.Errorf("%w: invalid substitute name bounds (offset=%d len=%d buf=%d)", ErrUnresolvableReparsePoint, subOffset, subLen, len(buf))
	}
	u16 := make([]uint16, subLen/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(buf[start+i*2 : start+i*2+2])
	}
	target := string(utf16.Decode(u16))
	return StripExtendedLengthPrefix(target), nil
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
