package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// A scheduled wake-up runs unattended in another process, so what the session
// was allowed to do is recorded with the schedule and restored here. Every
// check fails the schedule rather than falling back to the daemon's defaults.

// postureRank orders postures from least to most access.
var postureRank = map[string]int{flags.PostureStrict: 0, flags.PostureDev: 1, flags.PostureYolo: 2}

// scheduledMode names the permission mode this session is running under, or ""
// when it cannot be told, which the daemon refuses.
func (h *harnessHost) scheduledMode() string {
	if h.isPlanMode() {
		return permissionModePlan
	}
	if h.reg == nil {
		return ""
	}
	posture, _, err := h.reg.String(flags.HarnessPosture)
	if err != nil {
		return ""
	}
	switch posture {
	case flags.PostureStrict:
		return permissionModeAsk
	case flags.PostureDev:
		return permissionModeAuto
	case flags.PostureYolo:
		return permissionModeFullAccess
	}
	return ""
}

// weakenedSettings lists the safety settings off their safest value as
// key=value. The posture is left out: the permission mode carries it.
func weakenedSettings(reg *flags.Registry) []string {
	if reg == nil {
		return nil
	}
	var out []string
	for _, v := range reg.Weakened() {
		if v.Key != flags.HarnessPosture {
			out = append(out, v.Key+"="+v.Raw)
		}
	}
	return out
}

// scheduledRegistry returns a private copy of the daemon's registry holding the
// stricter of the daemon's posture and the scheduled one, and whether the turn
// is plan-mode. The daemon's own registry is not touched.
func scheduledRegistry(base *flags.Registry, sched session.Schedule) (*flags.Registry, bool, error) {
	posture, ok := postureForPermissionMode(sched.PermissionMode)
	if !ok {
		if sched.PermissionMode == "" {
			return nil, false, errors.New("the schedule records no readable permission mode; schedule the session again")
		}
		return nil, false, fmt.Errorf("the schedule records an unknown permission mode %q", sched.PermissionMode)
	}
	for _, setting := range weakenedSettings(base) {
		if !slices.Contains(sched.WeakenedSettings, setting) {
			return nil, false, fmt.Errorf("the daemon runs with %s, which was not so when the session was scheduled", setting)
		}
	}
	own, _, err := base.String(flags.HarnessPosture)
	if err != nil {
		return nil, false, err
	}
	rank, ok := postureRank[own]
	if !ok {
		return nil, false, fmt.Errorf("the daemon's posture %q is not one this can compare", own)
	}
	if rank < postureRank[posture] {
		posture = own
	}

	run, err := newRegistry(configPath())
	if err != nil {
		return nil, false, fmt.Errorf("loading settings for the scheduled turn: %w", err)
	}
	for _, key := range base.Keys() {
		want, err := base.Lookup(key)
		if err != nil {
			return nil, false, err
		}
		have, err := run.Lookup(key)
		if err == nil && have.Raw == want.Raw {
			continue
		}
		if err := run.Set(flags.Human, key, want.Raw); err != nil {
			return nil, false, fmt.Errorf("carrying %s into the scheduled turn: %w", key, err)
		}
	}
	if err := run.Set(flags.Human, flags.HarnessPosture, posture); err != nil {
		return nil, false, err
	}
	return run, isPlanPermissionMode(sched.PermissionMode), nil
}

// checkScheduledWorkspace refuses a wake-up recorded for any directory but the
// one this daemon serves.
func checkScheduledWorkspace(workDir string) error {
	if strings.TrimSpace(workDir) == "" {
		return errors.New("the schedule records no workspace")
	}
	want, err := os.Stat(workDir)
	if err != nil {
		return fmt.Errorf("the scheduled workspace %s cannot be read: %w", workDir, err)
	}
	root := projectRoot()
	have, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("the daemon's workspace %s cannot be read: %w", root, err)
	}
	if !os.SameFile(want, have) {
		return fmt.Errorf("the scheduled workspace %s is not the one this daemon serves (%s)", workDir, root)
	}
	return nil
}

var (
	scheduledSessionMu    sync.Mutex
	scheduledSessionLocks = map[string]chan struct{}{}
)

// lockScheduledSession lets one wake-up of a session run at a time, so a second
// loads the history the first saved.
func lockScheduledSession(ctx context.Context, key string) (func(), error) {
	scheduledSessionMu.Lock()
	lock := scheduledSessionLocks[key]
	if lock == nil {
		lock = make(chan struct{}, 1)
		scheduledSessionLocks[key] = lock
	}
	scheduledSessionMu.Unlock()
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
