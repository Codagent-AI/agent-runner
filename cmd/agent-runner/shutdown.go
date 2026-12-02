package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync"
	"syscall"

	iexec "github.com/codagent/agent-runner/internal/exec"
)

// shutdownSignalContext returns a context canceled by SIGTERM, SIGINT, or
// SIGHUP. A signal the parent chose to ignore (nohup, a background job) stays
// ignored.
func shutdownSignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	signals := []os.Signal{syscall.SIGTERM}
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			signals = append(signals, sig)
		}
	}
	return signal.NotifyContext(parent, signals...)
}

// agentShutdown cancels a headless run's agent invocations on a shutdown
// signal. Signals are captured only while an agent is running, so they keep
// their default behavior otherwise. After a signal they stay captured, so a
// repeated one cannot cut cleanup short.
type agentShutdown struct {
	mu      sync.Mutex
	active  int
	signals context.Context
	stop    context.CancelFunc
	drained chan struct{}
}

// run executes one agent invocation. Once interrupted, it returns only after
// every overlapping invocation (a parent and its called agent) has cleaned up.
func (s *agentShutdown) run(options *iexec.AgentProcessOptions, next func(*iexec.AgentProcessOptions) (iexec.ProcessResult, error)) (iexec.ProcessResult, error) {
	signals, ok := s.begin()
	if !ok {
		return iexec.ProcessResult{}, iexec.ErrRunInterrupted
	}
	parent := options.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer context.AfterFunc(signals, cancel)()
	supervised := *options
	supervised.Context = ctx
	result, err := next(&supervised)
	if s.end() {
		err = errors.Join(iexec.ErrRunInterrupted, err)
	}
	return result, err
}

func (s *agentShutdown) begin() (context.Context, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signals != nil && s.signals.Err() != nil {
		return nil, false
	}
	if s.signals == nil {
		s.signals, s.stop = shutdownSignalContext(context.Background())
		s.drained = make(chan struct{})
	}
	s.active++
	return s.signals, true
}

func (s *agentShutdown) end() (interrupted bool) {
	s.mu.Lock()
	s.active--
	interrupted = s.signals.Err() != nil
	last, drained := s.active == 0, s.drained
	if last && !interrupted {
		s.stop()
		s.signals = nil
	}
	s.mu.Unlock()
	if interrupted {
		if last {
			close(drained)
		}
		<-drained
	}
	return interrupted
}
