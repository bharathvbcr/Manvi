package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/anthropicaccount"
)

// The link-time stamp is what the release build sets; the version subcommand
// itself is tested in package anthropicaccount.
func TestStampedVersionIsWhatTheBinaryReports(t *testing.T) {
	prev := stampedVersion
	t.Cleanup(func() { stampedVersion = prev })
	stampedVersion = " v1.2.3 "
	if got := anthropicaccount.VersionString(stampedVersion); got != "v1.2.3" {
		t.Errorf("stamped version = %q, want v1.2.3", got)
	}
	stampedVersion = ""
	if got := anthropicaccount.VersionString(stampedVersion); strings.TrimSpace(got) == "" {
		t.Error("an unstamped build reports an empty version")
	}
}
