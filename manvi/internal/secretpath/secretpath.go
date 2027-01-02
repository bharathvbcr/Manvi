// Package secretpath provides a shared Windows-aware secret-path spelling
// classifier for diff withholding and PR review filters. It combines
// DevCouncil's policy.SecretPathSpelling with winpath's per-segment Windows
// alias normalization and unsafe-path checks so Windows trailing dots,
// trailing spaces, and NTFS Alternate Data Stream suffixes cannot bypass
// secret-path filters.
package secretpath

import (
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
)

// Classification describes whether a path spelling is safe, names a secret
// path (directly or after Windows alias normalization), or is a non-secret
// unsafe Windows path.
type Classification int

const (
	// Safe means the path spelling is neither a secret path nor an unsafe
	// Windows path alias.
	Safe Classification = iota
	// Secret means the path spelling matches policy.SecretPathSpelling either
	// as written or after stripping Windows ADS suffixes and trailing dots or
	// spaces from each segment.
	Secret
	// UnsafeWindowsPath means the path spelling is not a secret path, but
	// contains a Windows path-aliasing hazard detected by winpath.HasUnsafePath.
	UnsafeWindowsPath
)

// Classify judges raw for secret-path and Windows path-aliasing hazards.
// Secret spellings take precedence over UnsafeWindowsPath so Windows-aliased
// credential paths (such as "id_rsa.", "server.pem.", "secrets./token",
// ".aws /credentials", and "id_rsa.::$DATA") report Secret rather than a
// generic unsafe path.
func Classify(raw string) Classification {
	if policy.SecretPathSpelling(raw) {
		return Secret
	}
	normalized := winpath.StripPathADSAndTrailing(winpath.UnwrapAndSettle(raw))
	if normalized != "" && normalized != raw && policy.SecretPathSpelling(normalized) {
		return Secret
	}
	if winpath.HasUnsafePath(raw) {
		return UnsafeWindowsPath
	}
	return Safe
}

// IsSecret reports whether raw is classified as a secret path (directly or
// after Windows alias normalization).
func IsSecret(raw string) bool {
	return Classify(raw) == Secret
}

// IsSecretOrUnsafe reports whether raw is classified as either a secret path
// or a non-secret unsafe Windows path.
func IsSecretOrUnsafe(raw string) bool {
	return Classify(raw) != Safe
}
