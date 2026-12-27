//go:build linux

package sandbox

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// capabilityBits are the capabilities a sandboxed command may keep; all are
// below 32.
var capabilityBits = map[string]uint32{
	"CAP_CHOWN":        unix.CAP_CHOWN,
	"CAP_DAC_OVERRIDE": unix.CAP_DAC_OVERRIDE,
	"CAP_FOWNER":       unix.CAP_FOWNER,
}

// permittedCapabilities reads the calling thread's permitted set, bits 0-31.
func permittedCapabilities() (uint32, error) {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return 0, fmt.Errorf("sandbox: reading capabilities failed: %w", err)
	}
	return data[0].Permitted, nil
}

// heldRootCapabilities returns those of names that this process holds and a
// program it starts would hold too. It returns none unless it runs as root:
// for anyone else bwrap would grant them, inside its user namespace, to a
// command that had none.
func heldRootCapabilities(names []string) []string {
	if os.Getuid() != 0 {
		return nil
	}
	permitted, err := permittedCapabilities()
	if err != nil {
		return nil
	}
	var held []string
	for _, name := range names {
		bit, known := capabilityBits[name]
		if !known || permitted&(1<<bit) == 0 {
			continue
		}
		if bounded, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, uintptr(bit), 0, 0, 0); err != nil || bounded != 1 {
			continue
		}
		held = append(held, name)
	}
	return held
}

// dropCapabilitiesForLandlock removes every capability from the calling thread
// but CAP_DAC_OVERRIDE, which root needs to write to another user's checkout
// and which Landlock still confines to the allowed paths. CAP_CHOWN and
// CAP_FOWNER go as well: Landlock does not restrict changing a file's owner or
// mode, so here they would reach every file on the host.
//
// The caller has set no_new_privs, under which exec cannot give root the
// dropped ones back.
func dropCapabilitiesForLandlock() error {
	permitted, err := permittedCapabilities()
	if err != nil {
		return err
	}
	kept := permitted & (1 << unix.CAP_DAC_OVERRIDE)
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := [2]unix.CapUserData{{Effective: kept, Permitted: kept}}
	if err := unix.Capset(&hdr, &data[0]); err != nil {
		return fmt.Errorf("sandbox: dropping capabilities failed: %w", err)
	}
	return nil
}
