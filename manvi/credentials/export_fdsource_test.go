package credentials

// ResetFDSourceForTest forgets what ClaimFD kept, so each test starts from a
// process that was never handed a credential fd.
func ResetFDSourceForTest() {
	fdMu.Lock()
	fdVarSecrets = nil
	fdMu.Unlock()
}
