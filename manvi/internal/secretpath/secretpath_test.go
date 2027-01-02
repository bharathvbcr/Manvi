package secretpath

import "testing"

func TestClassifyWindowsAliasedSecrets(t *testing.T) {
	secrets := []string{
		".env",
		"id_rsa",
		"id_rsa.",
		"server.pem.",
		"secrets./token",
		".aws /credentials",
		"id_rsa.::$DATA",
		"a/id_rsa.",
		"b/server.pem.",
		"a/secrets./token",
		"b/.aws /credentials",
		"a/id_rsa.::$DATA",
		`secrets.\token`,
		`.aws \credentials`,
		`"id_rsa."/`,
	}
	for _, p := range secrets {
		if got := Classify(p); got != Secret {
			t.Errorf("Classify(%q) = %v, want Secret (%v)", p, got, Secret)
		}
		if !IsSecret(p) {
			t.Errorf("IsSecret(%q) = false, want true", p)
		}
		if !IsSecretOrUnsafe(p) {
			t.Errorf("IsSecretOrUnsafe(%q) = false, want true", p)
		}
	}
}

func TestClassifyNonSecretUnsafeWindowsPaths(t *testing.T) {
	unsafe := []string{
		"notes.txt.",
		"sub/readme.md ",
		"sub/CON",
		"sub/NUL.txt",
		"readme.md::$DATA",
		"C:foo.go",
	}
	for _, p := range unsafe {
		if got := Classify(p); got != UnsafeWindowsPath {
			t.Errorf("Classify(%q) = %v, want UnsafeWindowsPath (%v)", p, got, UnsafeWindowsPath)
		}
		if IsSecret(p) {
			t.Errorf("IsSecret(%q) = true, want false", p)
		}
		if !IsSecretOrUnsafe(p) {
			t.Errorf("IsSecretOrUnsafe(%q) = false, want true", p)
		}
	}
}

func TestClassifySafePaths(t *testing.T) {
	safe := []string{
		"",
		"main.go",
		"pkg/foo.go",
		".gitignore",
		".github/workflows/verify.yml",
		"a..b/c.txt",
	}
	for _, p := range safe {
		if got := Classify(p); got != Safe {
			t.Errorf("Classify(%q) = %v, want Safe (%v)", p, got, Safe)
		}
		if IsSecret(p) {
			t.Errorf("IsSecret(%q) = true, want false", p)
		}
		if IsSecretOrUnsafe(p) {
			t.Errorf("IsSecretOrUnsafe(%q) = true, want false", p)
		}
	}
}
