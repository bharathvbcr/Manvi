package serve

// reserveFaultStack grows the calling goroutine's stack before a request runs.
//
// Windows writes an exception's record and register state on the stack of the
// goroutine that faulted. With wide vector registers that can be more than a
// small stack has left, and the runtime then ends the process instead of
// raising the panic recoveredTo is there to catch. A nil dereference in a
// request took the whole server down that way. The stack may shrink again at a
// later collection, so this makes the crash unlikely, not impossible.
//
//go:noinline
func reserveFaultStack() {
	var room [32 << 10]byte
	touch(&room)
}

//go:noinline
func touch(room *[32 << 10]byte) { room[0] = 1 }
