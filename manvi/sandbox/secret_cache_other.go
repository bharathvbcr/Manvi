//go:build !linux && !darwin

package sandbox

// lstatDirStamp reports no reliable directory stamp on this platform so
// SecretPathCache falls back to a full stateless FindSecretPaths walk.
func lstatDirStamp(string) (dirStamp, bool, bool) {
	return dirStamp{}, false, false
}
