package anthropicaccount

import (
	"errors"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestSecurityCLIMapsAMissingItem checks the one assumption about security(1)
// the fake cannot: that a missing item exits 44 and reads as ErrItemMissing,
// not as a failure that would hide the "add it with" remedy. It asks for a
// service nobody has, so no secret is read.
func TestSecurityCLIMapsAMissingItem(t *testing.T) {
	if _, err := os.Stat("/usr/bin/security"); err != nil {
		t.Skip("no /usr/bin/security")
	}
	kc := SecurityCLI{User: "anthropic-account-test", Timeout: 30 * time.Second}
	service := "anthropic-account-test-absent-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := kc.Read(service); !errors.Is(err, ErrItemMissing) {
		t.Fatalf("read of an absent item: %v, want ErrItemMissing", err)
	}
	ok, err := kc.Has(service)
	if err != nil || ok {
		t.Fatalf("has of an absent item: %v, %v", ok, err)
	}
}
