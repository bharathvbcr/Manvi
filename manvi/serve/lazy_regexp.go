package serve

import (
	"regexp"
	"sync/atomic"
)

// lazyRegexp compiles expr on first use: every manvi command would pay for
// it at start. A sync.OnceValue would still allocate there.
type lazyRegexp struct {
	expr string
	re   atomic.Pointer[regexp.Regexp]
}

func (l *lazyRegexp) get() *regexp.Regexp {
	if re := l.re.Load(); re != nil {
		return re
	}
	re := regexp.MustCompile(l.expr)
	l.re.Store(re)
	return re
}
