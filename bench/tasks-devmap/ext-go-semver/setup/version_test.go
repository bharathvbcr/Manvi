package semver

import "testing"

func TestParseAndString(t *testing.T) {
	v, err := Parse("v2.4.1-beta.1+exp.sha.5114f85")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if v.Major != 2 || v.Minor != 4 || v.Patch != 1 {
		t.Fatalf("unexpected core version: %+v", v)
	}
	if v.Prerelease != "beta.1" || v.Metadata != "exp.sha.5114f85" {
		t.Fatalf("unexpected prerelease/metadata: %+v", v)
	}
	if got := v.String(); got != "2.4.1-beta.1+exp.sha.5114f85" {
		t.Fatalf("String() = %q, want %q", got, "2.4.1-beta.1+exp.sha.5114f85")
	}
}

func TestCompareCore(t *testing.T) {
	a, _ := Parse("1.2.3")
	b, _ := Parse("1.2.4")
	if Compare(a, b) != -1 {
		t.Fatalf("expected 1.2.3 < 1.2.4")
	}
	if Compare(b, a) != 1 {
		t.Fatalf("expected 1.2.4 > 1.2.3")
	}
	if Compare(a, a) != 0 {
		t.Fatalf("expected 1.2.3 == 1.2.3")
	}
}
