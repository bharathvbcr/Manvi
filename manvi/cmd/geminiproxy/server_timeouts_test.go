package main

import (
	"net/http"
	"testing"
)

func TestNewServerBoundsSlowAndIdleClients(t *testing.T) {
	srv := newServer("127.0.0.1:0", http.NewServeMux())
	if srv.ReadHeaderTimeout <= 0 {
		t.Error("ReadHeaderTimeout is unset: a client that never finishes its headers is held forever")
	}
	if srv.IdleTimeout <= 0 {
		t.Error("IdleTimeout is unset: an idle kept-alive connection is held forever")
	}
}
