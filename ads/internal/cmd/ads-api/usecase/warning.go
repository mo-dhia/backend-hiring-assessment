package usecase

import (
	"sync/atomic"
	"time"
)

// Allow one outstanding diagnostic per operation, even if the sink blocks.
// Only call this with a fixed message and non-sensitive fields.
type warning struct{ busy atomic.Bool }

func (w *warning) report(write func()) {
	if !w.busy.CompareAndSwap(false, true) {
		return
	}
	go func() {
		write()
		time.AfterFunc(time.Minute, func() { w.busy.Store(false) })
	}()
}
