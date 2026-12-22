//go:build !unix

package main

import "errors"

func spawnDetachedServeDaemon(string) error {
	return errors.New("detached unix-socket manvi serve daemon is only supported on Unix platforms")
}
