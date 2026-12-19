package main

import (
	"os"
	"testing"
)

// TestMain lets the test binary stand in for a shell-script fake on Windows;
// see writeShFake. Everywhere else it only runs the tests.
func TestMain(m *testing.M) {
	if code, ran := runShFakeIfAsked(); ran {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// writeShFake writes a fake harness binary whose behaviour is the sh script
// body (which starts with its #! line) and returns the path to run it by.
//
// On Unix that is the script itself, made executable. Windows runs no
// scripts by their #! line and finds programs by extension, so there the test
// binary is copied to path+".exe" with the script beside it, and that copy
// runs the script under Git for Windows' sh (see runShFakeIfAsked). The
// fakes' behaviour, and what the tests assert about it, are the same on both.
func writeShFake(t *testing.T, path, script string) string {
	t.Helper()
	bin, err := installShFake(path, script)
	if err != nil {
		t.Fatalf("write fake %s: %v", path, err)
	}
	return bin
}
