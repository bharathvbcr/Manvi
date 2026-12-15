// Package childgroup carries child process-group lifecycle hooks on a context.
//
// It is a leaf so that the package which starts managed runs (codingagent) can
// attach hooks without importing the agent tool surface (devcouncil), which
// TestManagedRunsHaveNoPathToTheBoardTools forbids; devcouncil's runProc reads
// them back.
package childgroup

import "context"

// Hooks receives a child process group's start and exit. Hosts use them to
// register and unregister active child build and test groups with memguard.
type Hooks struct {
	OnStart func(pgid int)
	OnExit  func(pgid int)
}

type hooksKey struct{}

// With attaches hooks to ctx. They are the only way to observe a child's
// group: there is no process-wide fallback, so a run sees the children started
// under its own context and never another session's.
func With(ctx context.Context, onStart, onExit func(pgid int)) context.Context {
	if onStart == nil && onExit == nil {
		return ctx
	}
	return context.WithValue(ctx, hooksKey{}, &Hooks{OnStart: onStart, OnExit: onExit})
}

// From returns the hooks attached to ctx, or nil.
func From(ctx context.Context) *Hooks {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(hooksKey{}).(*Hooks)
	return h
}
