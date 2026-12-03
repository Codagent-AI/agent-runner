package liverun

import (
	"context"
	"errors"
	"time"
)

// ErrQuitRequested is the cancellation cause for agent invocations stopped
// because the user quit the live-run TUI.
var ErrQuitRequested = errors.New("live-run quit requested")

// quitGroupReapWait bounds how long a quit-canceled invocation waits for its
// process group to disappear after the final SIGKILL.
const quitGroupReapWait = 2 * time.Second

// QuitResult reports what StopForQuit did.
type QuitResult struct {
	// Canceled is the number of supervised agent invocations that were
	// running and were asked to stop.
	Canceled int
	// TimedOut is true when at least one canceled invocation had not been
	// reaped before the timeout.
	TimedOut bool
}

// activeAgent tracks one supervised agent invocation that StopForQuit can
// cancel. done is closed once the process group has been cleaned up.
type activeAgent struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// StopForQuit stops the run on behalf of a user who quit the live-run TUI.
// It cancels every running supervised agent invocation and waits, up to
// timeout, for their process groups to be cleaned up. From the moment it is
// called, the runner goroutine is held before any later step or process
// launch, and a canceled invocation never returns to the runner. The run's
// persisted state therefore stays exactly as it was mid-step, so the run is
// resumable. The caller is expected to exit the process afterwards.
func (c *Coordinator) StopForQuit(timeout time.Duration) QuitResult {
	c.mu.Lock()
	c.quitting = true
	agents := make([]*activeAgent, 0, len(c.agents))
	for agent := range c.agents {
		agents = append(agents, agent)
	}
	c.mu.Unlock()

	for _, agent := range agents {
		agent.cancel(ErrQuitRequested)
	}
	result := QuitResult{Canceled: len(agents)}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for _, agent := range agents {
		select {
		case <-agent.done:
		case <-deadline.C:
			result.TimedOut = true
			return result
		}
	}
	return result
}

// isQuitting reports whether StopForQuit has been called.
func (c *Coordinator) isQuitting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.quitting
}

// holdIfQuitting parks the calling (runner) goroutine once the user has quit,
// so no later step or process starts and no result is recorded. The process
// exits shortly after StopForQuit returns.
func (c *Coordinator) holdIfQuitting() {
	if c.isQuitting() {
		<-c.halt
	}
}

// beginAgent registers a supervised agent invocation so StopForQuit can
// cancel it. It parks instead when the user has already quit.
func (c *Coordinator) beginAgent(parent context.Context) (context.Context, *activeAgent) {
	ctx, cancel := context.WithCancelCause(parent)
	agent := &activeAgent{cancel: cancel, done: make(chan struct{})}
	c.mu.Lock()
	if c.quitting {
		c.mu.Unlock()
		cancel(ErrQuitRequested)
		<-c.halt
		return ctx, agent
	}
	c.agents[agent] = struct{}{}
	count := len(c.agents)
	c.mu.Unlock()
	c.send(ActiveAgentsMsg{Count: count})
	return ctx, agent
}

// endAgent unregisters an invocation after its process has been waited on.
// When the invocation was stopped by a quit, it signals cleanup and parks so
// the canceled step never reports back to the runner.
func (c *Coordinator) endAgent(agent *activeAgent) {
	c.mu.Lock()
	delete(c.agents, agent)
	count := len(c.agents)
	quitting := c.quitting
	c.mu.Unlock()
	close(agent.done)
	if quitting {
		<-c.halt
		return
	}
	c.send(ActiveAgentsMsg{Count: count})
}
