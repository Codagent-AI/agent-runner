package exec

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// ShutdownSignalContext returns a context canceled by SIGTERM, SIGINT, or
// SIGHUP. A signal the parent chose to ignore (nohup, a background job) stays
// ignored.
func ShutdownSignalContext() (context.Context, context.CancelFunc) {
	signals := []os.Signal{syscall.SIGTERM}
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			signals = append(signals, sig)
		}
	}
	return signal.NotifyContext(context.Background(), signals...)
}
