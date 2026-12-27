package serve

import (
	"fmt"
	"runtime/debug"
	"sync"
)

// maxPRContextQueries is how many DevMap context parts are asked for at once.
// Each part asks its own questions in order, so this is also the most queries
// one review has in flight here.
const maxPRContextQueries = 4

// runPRContextParts runs independent context parts, at most limit at a time,
// and returns once every one has finished. Each part writes only its own
// result, which the caller reads afterwards, so the order parts finish in
// cannot show in the prompt.
//
// A part's panic is raised again here, on the caller's goroutine, where the
// op's own recovery handles it as it did when the parts ran in turn.
func runPRContextParts(limit int, parts ...func()) {
	slots := make(chan struct{}, max(limit, 1))
	var (
		wg       sync.WaitGroup
		once     sync.Once
		panicked error
	)
	for _, part := range parts {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					once.Do(func() { panicked = fmt.Errorf("DevMap context part: %v\n%s", r, debug.Stack()) })
				}
				<-slots
			}()
			reserveFaultStack()
			part()
		})
	}
	wg.Wait()
	if panicked != nil {
		panic(panicked)
	}
}
