package cmd

import (
	"context"
	"time"
)

// draftWriteGrace bounds a provider write after its caller left. A write that
// is still unanswered then ends, so it cannot hold the source or a shutdown.
var draftWriteGrace = time.Minute

// draftWriteContext returns the context for one draft write to a provider. A
// write in flight outlives its caller by up to draftWriteGrace: when it is cut
// off, the provider may keep a draft that msgvault never records, and a retry
// then writes a second one. A caller that already left starts no write, and a
// connected caller gets no new limit.
//
// The command keeps its goroutine, source lock, and operation gate until the
// write returns, so a daemon shutdown waits for it before closing the store.
func draftWriteContext(caller context.Context) (context.Context, context.CancelFunc) {
	if caller.Err() != nil {
		return context.WithCancel(caller)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(caller))
	stop := context.AfterFunc(caller, func() {
		timer := time.NewTimer(draftWriteGrace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-ctx.Done():
		}
	})
	return ctx, func() {
		stop()
		cancel()
	}
}
