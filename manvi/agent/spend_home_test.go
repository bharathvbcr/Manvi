package agent

import (
	"strings"
	"testing"
)

// A blank home has no underlying error. It used to be reported as "<nil>".
func TestSpendHomeDirNamesABlankHome(t *testing.T) {
	t.Setenv("HOME", "  ")
	t.Setenv("USERPROFILE", "  ")
	home, err := spendHomeDir("home")
	if err == nil {
		t.Fatalf("spendHomeDir = %q, want an error for a blank home", home)
	}
	if strings.Contains(err.Error(), "nil") || !strings.Contains(err.Error(), "blank") {
		t.Errorf("error = %q, want it to say the home is blank", err)
	}
}
