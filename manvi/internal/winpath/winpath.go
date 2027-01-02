// Package winpath centralizes cross-platform Windows path-alias validation,
// extended-length path normalization, case-folded path overlap checks, and
// OS-aware NTFS reparse-point (junction) resolution for Manvi's security
// boundaries. Windows path aliases are checked lexically, so a test of them runs
// on any host; IsUNCOrDevicePath refuses device names on Windows only.
package winpath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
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
// reserved DOS device (CON, PRN, AUX, NUL, CONIN$, CONOUT$, CLOCK$,
// COM0-COM9, LPT0-LPT9, and superscript COM/LPT digits ¹/²/³),
// case-insensitively, ignoring extensions (e.g. "CON.txt"), alternate data
// streams (e.g. "NUL::$DATA"), and trailing dots or spaces.
func IsReservedDeviceName(component string) bool {
	base := StripADSAndTrailing(component)
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	base = strings.TrimRight(base, " ")
	if base == "" {
		return false
	}
	upper := strings.ToUpper(base)
	switch upper {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$":
		return true
	}
	if strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT") {
		suffix := upper[3:]
		r, size := utf8.DecodeRuneInString(suffix)
		if size > 0 && size == len(suffix) {
			if (r >= '0' && r <= '9') || r == '\u00b9' || r == '\u00b2' || r == '\u00b3' {
				return true
			}
		}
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

// NormalizeSecretMatchPath splits p on '/' and '\', applies
// StripADSAndTrailing to each non-navigation segment (leaving "", ".", and
// ".." intact), and joins the resulting segments with '/'. Clean slash paths
// containing no '\', ':', or trailing '.'/' ' on any non-navigation segment
// are returned unchanged without allocating.
func NormalizeSecretMatchPath(p string) string {
	if !needsSecretPathNormalization(p) {
		return p
	}
	var b strings.Builder
	b.Grow(len(p))
	segStart := 0
	for i := 0; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' && p[i] != '\\' {
			continue
		}
		if segStart > 0 {
			b.WriteByte('/')
		}
		seg := p[segStart:i]
		if seg != "" && seg != "." && seg != ".." {
			seg = StripADSAndTrailing(seg)
		}
		b.WriteString(seg)
		segStart = i + 1
	}
	return b.String()
}

func needsSecretPathNormalization(p string) bool {
	segStart := 0
	for i := range len(p) {
		c := p[i]
		if c == '\\' || c == ':' {
			return true
		}
		if c == '/' {
			if segmentNeedsTrim(p[segStart:i]) {
				return true
			}
			segStart = i + 1
		}
	}
	return segmentNeedsTrim(p[segStart:])
}

func segmentNeedsTrim(seg string) bool {
	if len(seg) == 0 || seg == "." || seg == ".." {
		return false
	}
	last := seg[len(seg)-1]
	return last == '.' || last == ' '
}

// StripPathADSAndTrailing normalizes backslashes to forward slashes and strips
// any NTFS Alternate Data Stream suffix and trailing dots or ASCII spaces from
// each slash-separated path segment using StripADSAndTrailing. Empty segments,
// ".", "..", and a leading Windows drive prefix (e.g. "C:") are preserved.
func StripPathADSAndTrailing(raw string) string {
	if raw == "" {
		return ""
	}
	normalized := strings.ReplaceAll(raw, `\`, "/")
	parts := strings.Split(normalized, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			continue
		}
		if i == 0 && len(parts) > 1 && IsDrivePrefix(part) {
			continue
		}
		parts[i] = StripADSAndTrailing(part)
	}
	return strings.Join(parts, "/")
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

// StripNamespacePrefix strips Windows extended-length (`\\?\`), Win32 device
// (`\\.\`), and NT object manager (`\??\`) prefixes from p, tolerating any
// combination of forward and backward slashes. UNC variants such as
// `\\?\UNC\server\share`, `\\.\UNC\server\share`, and `//?/UNC/server/share`
// are rewritten to standard UNC prefixes (`\\server\share` or `//server/share`).
func StripNamespacePrefix(p string) string {
	trimmed := strings.TrimSpace(p)
	if !hasWinNamespacePrefix(trimmed) {
		return trimmed
	}
	rest := trimmed[4:]
	if len(rest) > 4 && strings.EqualFold(rest[:3], "UNC") && isPathSep(rest[3]) {
		if trimmed[0] == '/' {
			return "//" + rest[4:]
		}
		return `\\` + rest[4:]
	}
	if _, _, ok := SplitDrivePrefix(rest); ok {
		return rest
	}
	return trimmed
}

// StripExtendedLengthPrefix strips Windows extended-length, Win32 device, and
// NT object manager prefixes from p. It delegates to StripNamespacePrefix.
func StripExtendedLengthPrefix(p string) string {
	return StripNamespacePrefix(p)
}

func isPathSep(b byte) bool {
	return b == '/' || b == '\\'
}

func hasWinNamespacePrefix(s string) bool {
	if len(s) < 4 || !isPathSep(s[0]) || !isPathSep(s[3]) {
		return false
	}
	if isPathSep(s[1]) && (s[2] == '?' || s[2] == '.') {
		return true
	}
	if s[1] == '?' && s[2] == '?' {
		return true
	}
	return false
}

// IsUNCOrDevicePath reports whether p is a Windows UNC share path (including
// forward-slash, backslash, and mixed-slash prefixes such as //host/share,
// \\host\share, /\host/share, \/host/share), a Win32 device or extended-length
// namespace path (\\.\, \\?\, //./, //?/), an NT object manager path (\??\,
// /??/) or contains a NUL byte. On Windows it also reports a reserved DOS device
// name component (CON, PRN, AUX, NUL, COM0-COM9, LPT0-LPT9, etc.). Elsewhere
// those are ordinary names, so that a folder such as src/aux opens.
//
// The check is purely lexical, so TUI and workspace path boundaries can reject
// hazardous paths before any filesystem I/O. Only the device names depend on
// the host.
func IsUNCOrDevicePath(p string) bool {
	return isUNCOrDevicePath(p, runtime.GOOS == "windows")
}

// isUNCOrDevicePath is IsUNCOrDevicePath with the host's rule for device names
// supplied, so that both rules are tested on every host.
func isUNCOrDevicePath(p string, deviceNames bool) bool {
	if strings.ContainsRune(p, 0) {
		return true
	}
	s := strings.TrimSpace(p)
	if s == "" {
		return false
	}
	if hasWinNamespacePrefix(s) {
		return true
	}
	if len(s) >= 2 && isPathSep(s[0]) && isPathSep(s[1]) {
		return true
	}
	if !deviceNames {
		return false
	}
	normalized := strings.ReplaceAll(s, `\`, "/")
	parts := strings.Split(normalized, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			continue
		}
		if i == 0 && len(parts) > 1 && IsDrivePrefix(part) {
			continue
		}
		if IsReservedDeviceName(part) {
			return true
		}
	}
	return false
}

// CleanRelative normalizes a relative path into canonical slash-separated form
// identically on Windows, macOS, and Linux. It replaces backslashes with
// forward slashes before calling path.Clean, and rejects empty paths, Windows
// drive prefixes or drive-relative paths, rooted paths, parent-directory
// escapes (".."), "." (when allowDot is false), and any Windows path-aliasing
// hazards detected by HasUnsafePath.
func CleanRelative(raw string, allowDot bool) (string, error) {
	if raw == "" {
		return "", errors.New("winpath: relative path cannot be empty")
	}
	if IsDriveRelative(raw) {
		return "", fmt.Errorf("winpath: path %q is drive-relative", raw)
	}
	if _, _, hasDrive := SplitDrivePrefix(raw); hasDrive {
		return "", fmt.Errorf("winpath: path %q has a drive prefix", raw)
	}
	if HasUnsafePath(raw) {
		return "", fmt.Errorf("winpath: path %q contains an unsafe Windows path component", raw)
	}
	normalized := strings.ReplaceAll(raw, `\`, "/")
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("winpath: path %q is rooted", raw)
	}
	cleaned := path.Clean(normalized)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" {
		cleaned = "."
	}
	if cleaned == "." && !allowDot {
		return "", fmt.Errorf("winpath: path %q resolves to current directory", raw)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("winpath: path %q escapes relative root", raw)
	}
	if IsDriveRelative(cleaned) {
		return "", fmt.Errorf("winpath: path %q is drive-relative", raw)
	}
	if _, _, hasDrive := SplitDrivePrefix(cleaned); hasDrive {
		return "", fmt.Errorf("winpath: path %q has a drive prefix", raw)
	}
	if HasUnsafePath(cleaned) {
		return "", fmt.Errorf("winpath: path %q contains an unsafe Windows path component", raw)
	}
	return cleaned, nil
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
