package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// foundDcredact puts this test binary, which answers as dcredact, in dir/bin.
func foundDcredact(t *testing.T, dir string) hostprogram.Component {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bin", filepath.Base(self))
	if err := os.Link(self, path); err != nil {
		from, err := os.Open(self) // #nosec G304 -- this test's own binary
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = from.Close() }()
		to, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o700) //nolint:gosec // G302: an executable copy in TempDir
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(to, from); err != nil {
			t.Fatal(err)
		}
		if err := to.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return hostprogram.Component{Path: path}
}

// An install prefix that is itself a work tree, as Homebrew's is, holds a
// program that is run: it is not the project.
func TestEgressRunsAProgramFromAnInstallPrefixThatIsAWorkTree(t *testing.T) {
	t.Setenv("MANVI_PROJECT_ROOT", t.TempDir())
	prefix := t.TempDir()
	if err := os.Mkdir(filepath.Join(prefix, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	egress := serve.ModelEgress{Program: foundDcredact(t, prefix), Writable: agentWritable}
	if _, err := egress.Guard(context.Background(), "", &recordingModel{name: "cloud-stand-in"}); err != nil {
		t.Fatal(err)
	}
}

func TestEgressRefusesAProgramFoundInsideTheProject(t *testing.T) {
	project := t.TempDir()
	t.Setenv("MANVI_PROJECT_ROOT", project)
	egress := serve.ModelEgress{Program: foundDcredact(t, project), Writable: agentWritable}
	_, err := egress.Guard(context.Background(), "", &recordingModel{name: "cloud-stand-in"})
	if err == nil || !strings.Contains(err.Error(), "inside the project") {
		t.Fatalf("err = %v", err)
	}
}
