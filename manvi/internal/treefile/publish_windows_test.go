//go:build windows

package treefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// publishAnswering publishes "entry" with SingleLink into a fresh tree while the
// volume's answer for the staged file is answer, and reports the error and what
// the directory holds afterwards.
func publishAnswering(t *testing.T, answer func(root *os.Root, name string) error) (left []string, err error) {
	t.Helper()
	anchor, _ := tree(t)
	root := rootOf(t, anchor)
	saved := nameLinkCount
	t.Cleanup(func() { nameLinkCount = saved })
	nameLinkCount = func(r *os.Root, _ *os.File, _ fs.FileInfo, name string) (uint64, bool, error) {
		if err := answer(r, name); err != nil {
			return 0, false, err
		}
		return 1, true, nil
	}
	err = Publish(root, "entry", []byte("data"), PublishOptions{SingleLink: true})
	entries, rerr := os.ReadDir(anchor)
	if rerr != nil {
		t.Fatal(rerr)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, err
}

// A volume that does not list the file's names refuses the write as the typed
// unsupported answer, on write, naming the published name, and publishes
// nothing: neither the name nor the stage.
func TestAPublishOnAVolumeThatDoesNotListNamesIsTheTypedRefusal(t *testing.T) {
	left, err := publishAnswering(t, func(r *os.Root, name string) error {
		return &UnsupportedFileSystemError{
			Path: filepath.Join(r.Name(), name), FileSystem: "FAT32", Platform: "windows",
			Cause: fmt.Errorf("%w (rejected)", ErrLinkListUnsupported),
		}
	})
	var typed *UnsupportedFileSystemError
	if !errors.As(err, &typed) || !typed.OnWrite || !errors.Is(err, ErrLinkListUnsupported) ||
		!strings.HasSuffix(typed.Path, "entry") || errors.Is(err, ErrRefused) {
		t.Fatalf("Publish = %v (%+v); want the typed refusal on write, keeping ErrLinkListUnsupported, naming entry", err, typed)
	}
	if len(left) != 0 {
		t.Fatalf("a refused publish left %q", left)
	}
}

// A volume whose locality could not be told is a write that could not be
// verified: not the unsupported answer, not a refusal, and nothing published.
func TestAPublishOnAVolumeOfUnknownLocalityCouldNotBeVerified(t *testing.T) {
	left, err := publishAnswering(t, func(*os.Root, string) error {
		return fmt.Errorf("%w: %w", ErrVolumeLocalityUnknown, errors.New("GetDriveType failed"))
	})
	if !errors.Is(err, ErrVolumeLocalityUnknown) || errors.Is(err, ErrUnsupportedFileSystem) || errors.Is(err, ErrRefused) ||
		!strings.Contains(err.Error(), "could not tell whether") {
		t.Fatalf("Publish = %v; want could-not-verify, keeping ErrVolumeLocalityUnknown", err)
	}
	if len(left) != 0 {
		t.Fatalf("a publish that could not be verified left %q", left)
	}
}

// A freshly staged file that its volume says has its one name elsewhere is not
// passed as one that can be read back: the publish fails closed as
// could-not-verify, and nothing is published.
func TestAPublishWhoseStageIsNotItsOwnNameFailsClosed(t *testing.T) {
	left, err := publishAnswering(t, func(*os.Root, string) error { return errNotThisName })
	if !errors.Is(err, errNotThisName) || !errors.Is(err, errStageNotNamed) || errors.Is(err, ErrUnsupportedFileSystem) || errors.Is(err, ErrRefused) {
		t.Fatalf("Publish = %v; want could-not-verify for a stage that is not its own name", err)
	}
	if len(left) != 0 {
		t.Fatalf("a publish that could not be verified left %q", left)
	}
}

// On the runner's own volume, with nothing stubbed, a single-link publish lands
// and reads back.
func TestASingleLinkPublishOnTheRunnersVolumeReadsBack(t *testing.T) {
	anchor, _ := tree(t)
	root := rootOf(t, anchor)
	if err := Publish(root, "entry", []byte("data"), PublishOptions{SingleLink: true}); err != nil {
		t.Fatalf("Publish on the runner's volume: %v", err)
	}
	if data, err := ReadFile(root, "entry", ReadOptions{Limit: 1 << 10, SingleLink: true}); err != nil || string(data) != "data" {
		t.Fatalf("read back = %q, %v", data, err)
	}
}

// A volume that answers a confirmation query with ERROR_NOT_SUPPORTED (the
// volume or ID query, raw) refuses the write as could-not-confirm
// (ErrCannotConfirmSingleLink, which the artifact store words "could not
// verify"), not as an ordinary failure, and publishes nothing.
func TestAPublishAVolumeCannotConfirmIsCouldNotConfirm(t *testing.T) {
	if !errors.Is(windows.ERROR_NOT_SUPPORTED, errors.ErrUnsupported) {
		t.Fatal("ERROR_NOT_SUPPORTED does not match errors.ErrUnsupported on this Go, so cannotConfirm no longer sees the answer")
	}
	left, err := publishAnswering(t, func(*os.Root, string) error {
		return fmt.Errorf("asking the volume what it is: %w", windows.ERROR_NOT_SUPPORTED)
	})
	var typed *UnsupportedFileSystemError
	if !errors.Is(err, ErrCannotConfirmSingleLink) || !errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.As(err, &typed) || errors.Is(err, ErrRefused) {
		t.Fatalf("Publish = %v; want ErrCannotConfirmSingleLink keeping ERROR_NOT_SUPPORTED", err)
	}
	if len(left) != 0 {
		t.Fatalf("a refused publish left %q", left)
	}
}
