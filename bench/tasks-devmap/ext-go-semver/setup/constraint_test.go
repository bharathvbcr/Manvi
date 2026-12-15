package semver

import "testing"

func TestConstraintRegression(t *testing.T) {
	c, err := ParseConstraint("^1.2.0")
	if err != nil {
		t.Fatalf("ParseConstraint: %v", err)
	}
	v1, _ := Parse("1.9.0")
	v2, _ := Parse("2.0.0")
	v0, _ := Parse("1.1.9")
	if !c.Check(v1) {
		t.Fatalf("expected ^1.2.0 to accept 1.9.0")
	}
	if c.Check(v2) {
		t.Fatalf("expected ^1.2.0 to reject 2.0.0")
	}
	if c.Check(v0) {
		t.Fatalf("expected ^1.2.0 to reject 1.1.9")
	}
}
