//go:build !unix

package main

import (
	"context"
	"errors"
)

func spawnDetachedServeDaemon(context.Context, string, string, string) error {
	return errors.New("detached unix-socket manvi serve daemon is only supported on Unix platforms")
}

func startedServeDaemon(int) bool { return false }
