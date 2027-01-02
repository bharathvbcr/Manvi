//go:build !unix

package codingagent

// groupAlive reports groupProbeUnsupported off unix: DevCouncil's
// proc.ConfigureGroup and proc.KillGroup are no-ops here, so the agent has no
// process group to probe. Returning groupProbeUnsupported prevents sweepGroup
// from latching groupGone silently and causes close() verification to return
// ErrProcessGroupUnsupported so callers know orphan protection is unavailable.
func groupAlive(int) groupProbe { return groupProbeUnsupported }

// groupMembers is unsupported off unix and returns ErrProcessGroupUnsupported.
func groupMembers(int) ([]groupMember, error) {
	return nil, ErrProcessGroupUnsupported
}

// anyMemberInGroup fails closed if ever reached off unix.
func anyMemberInGroup(int, []groupMember) bool { return true }
