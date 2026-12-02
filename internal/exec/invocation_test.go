package exec

import (
	"bytes"
	"context"
	"errors"
	"io"
	stdexec "os/exec"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/codagent/agent-runner/internal/cli"
	"github.com/codagent/agent-runner/internal/control"
	"github.com/codagent/agent-runner/internal/interactive"
	"github.com/codagent/agent-runner/internal/model"
)

type invocationTestAdapter struct{}

func (*invocationTestAdapter) BuildArgs(*cli.BuildArgsInput) []string { return nil }
func (*invocationTestAdapter) DiscoverSessionID(*cli.DiscoverOptions) string {
	return "discovered-session"
}
func (*invocationTestAdapter) SupportsSystemPrompt() bool { return false }
func (*invocationTestAdapter) ProbeModel(string, string) (cli.ProbeStrength, error) {
	return cli.BinaryOnly, nil
}
func (*invocationTestAdapter) FilterOutput(raw string) string { return "filtered:" + raw }
func (*invocationTestAdapter) ExtractUsage(string) (cli.UsageExtraction, error) {
	cost := 0.25
	return cli.UsageExtraction{
		Usage: model.UsageRecord{
			Status: model.UsageCollected, CLI: "test", Source: "test",
			Tokens: model.TokenCounts{model.TokenInput: 12},
		},
		EstimatedCostUSD: &cost,
	}, nil
}

type invocationRecordingRunner struct {
	options chan AgentProcessOptions
	result  ProcessResult
	err     error
}

type isolatingInvocationRunner struct {
	started chan AgentProcessOptions
	release map[string]chan struct{}
}

func (r *isolatingInvocationRunner) RunShell(string, bool, string) (ProcessResult, error) {
	return ProcessResult{}, nil
}
func (r *isolatingInvocationRunner) RunAgent(options *AgentProcessOptions) (ProcessResult, error) {
	r.started <- *options
	select {
	case <-options.Context.Done():
		return ProcessResult{Started: true, ExitCode: -1, Stderr: options.Prefix + " canceled"}, options.Context.Err()
	case <-r.release[options.Prefix]:
		return ProcessResult{Started: true, Stdout: options.Prefix + " output"}, nil
	}
}
func (r *isolatingInvocationRunner) RunScript(string, []byte, bool, string) (ProcessResult, error) {
	return ProcessResult{}, nil
}

func (r *invocationRecordingRunner) RunShell(string, bool, string) (ProcessResult, error) {
	return ProcessResult{}, nil
}
func (r *invocationRecordingRunner) RunAgent(options *AgentProcessOptions) (ProcessResult, error) {
	r.options <- *options
	return r.result, r.err
}

func TestInvokeAgentRetainsLaunchEvidenceWhenRunningProcessIsCanceled(t *testing.T) {
	runner := &invocationRecordingRunner{
		options: make(chan AgentProcessOptions, 1),
		result:  ProcessResult{Started: true, ExitCode: -1, Stderr: "canceled"},
		err:     context.Canceled,
	}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: &usageIdentityTestAdapter{cli: "codex"},
		Args: []string{"test-agent"}, InvocationContext: cli.ContextAutonomousHeadless,
		CLI: "test",
	}, runner, &mockLogger{})
	if err != context.Canceled {
		t.Fatalf("InvokeAgent() error = %v, want context canceled", err)
	}
	if !got.CLILaunched || got.Outcome != OutcomeFailed || got.Stderr != "canceled" {
		t.Fatalf("InvokeAgent() result = %#v", got)
	}
}

func TestInvokeAgentAttachesRequestedIdentityAndFallsBackToInvocationModel(t *testing.T) {
	runner := &invocationRecordingRunner{
		options: make(chan AgentProcessOptions, 1),
		result:  ProcessResult{Started: true, ExitCode: 0, Stdout: "usage"},
	}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: &usageIdentityTestAdapter{cli: "codex"},
		Args: []string{"test-agent"}, InvocationContext: cli.ContextAutonomousHeadless,
		CLI: "codex", Model: "gpt-5.6-terra", Effort: "high",
	}, runner, &mockLogger{})
	if err != nil {
		t.Fatalf("InvokeAgent() error = %v", err)
	}
	want := model.InvocationIdentity{
		RequestedCLI: "codex", RequestedModel: "gpt-5.6-terra", RequestedEffort: "high",
		EffectiveCLI: "codex", EffectiveProvider: "openai", EffectiveModel: "gpt-5.6-terra", EffectiveEffort: "high",
		ProviderSource: model.IdentitySourceInvocation,
		ModelSource:    model.IdentitySourceInvocation, EffortSource: model.IdentitySourceInvocation,
	}
	if diff := cmp.Diff(want, got.Usage.Identity); diff != "" {
		t.Fatalf("usage identity mismatch (-want +got):\n%s", diff)
	}
}

func TestInvokeAgentPreservesTelemetryObservedModel(t *testing.T) {
	adapter := &usageIdentityTestAdapter{cli: "claude", provider: "anthropic", model: "claude-sonnet-5"}
	runner := &invocationRecordingRunner{
		options: make(chan AgentProcessOptions, 1),
		result:  ProcessResult{Started: true, ExitCode: 0, Stdout: "usage"},
	}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: adapter,
		Args: []string{"claude"}, InvocationContext: cli.ContextAutonomousHeadless,
		CLI: "claude", Model: "sonnet", Effort: "high",
	}, runner, &mockLogger{})
	if err != nil {
		t.Fatalf("InvokeAgent() error = %v", err)
	}
	if got.Usage.Identity.RequestedModel != "sonnet" || got.Usage.Identity.EffectiveModel != "claude-sonnet-5" || got.Usage.Identity.ModelSource != model.IdentitySourceTelemetry {
		t.Fatalf("usage identity = %+v", got.Usage.Identity)
	}
}

type usageIdentityTestAdapter struct {
	cli, provider, model string
}

func (*usageIdentityTestAdapter) BuildArgs(*cli.BuildArgsInput) []string { return nil }
func (*usageIdentityTestAdapter) DiscoverSessionID(*cli.DiscoverOptions) string {
	return ""
}
func (*usageIdentityTestAdapter) SupportsSystemPrompt() bool { return false }
func (*usageIdentityTestAdapter) ProbeModel(string, string) (cli.ProbeStrength, error) {
	return cli.BinaryOnly, nil
}
func (a *usageIdentityTestAdapter) ExtractUsage(string) (cli.UsageExtraction, error) {
	return cli.UsageExtraction{Usage: model.UsageRecord{
		Status: model.UsageCollected, CLI: a.cli, Provider: a.provider, Model: a.model,
		Tokens: model.TokenCounts{model.TokenInput: 1}, Source: "claude:result-event",
	}}, nil
}

func TestInvokeAgentAcceptsCopilotWaitDelayAfterCompleteTerminalOutput(t *testing.T) {
	raw := `{"type":"session.task_complete","data":{"summary":"recovered review","success":true}}` + "\n" +
		`{"type":"result","exitCode":0}` + "\n"
	runner := &invocationRecordingRunner{
		options: make(chan AgentProcessOptions, 1),
		result:  ProcessResult{Started: true, ExitCode: -1, Stdout: raw},
		err:     stdexec.ErrWaitDelay,
	}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: &cli.CopilotAdapter{},
		Args: []string{"copilot"}, InvocationContext: cli.ContextAutonomousHeadless,
		CLI: "copilot",
	}, runner, &mockLogger{})
	if err != nil {
		t.Fatalf("InvokeAgent() error = %v, want successful terminal output recovery", err)
	}
	if got.Outcome != OutcomeSuccess || got.ExitCode != 0 || got.Response != "recovered review" {
		t.Fatalf("InvokeAgent() result = %#v", got)
	}
}

func TestInvokeAgentKeepsShutdownInterruptionOverCopilotWaitDelayRecovery(t *testing.T) {
	raw := `{"type":"session.task_complete","data":{"summary":"recovered review","success":true}}` + "\n" +
		`{"type":"result","exitCode":0}` + "\n"
	runner := &invocationRecordingRunner{
		options: make(chan AgentProcessOptions, 1),
		result:  ProcessResult{Started: true, ExitCode: -1, Stdout: raw},
		err:     errors.Join(ErrRunInterrupted, stdexec.ErrWaitDelay),
	}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: &cli.CopilotAdapter{},
		Args: []string{"copilot"}, InvocationContext: cli.ContextAutonomousHeadless,
		CLI: "copilot",
	}, runner, &mockLogger{})
	if !errors.Is(err, ErrRunInterrupted) {
		t.Fatalf("InvokeAgent() error = %v, want ErrRunInterrupted", err)
	}
	if got.Outcome != OutcomeAborted {
		t.Fatalf("InvokeAgent() outcome = %v, want %v", got.Outcome, OutcomeAborted)
	}
}

func TestInvokeAgentPreservesCopilotWaitDelayAfterUnsuccessfulTaskCompletion(t *testing.T) {
	raw := `{"type":"session.task_complete","data":{"summary":"incomplete review","success":false}}` + "\n" +
		`{"type":"result","exitCode":0}` + "\n"
	runner := &invocationRecordingRunner{
		options: make(chan AgentProcessOptions, 1),
		result:  ProcessResult{Started: true, ExitCode: -1, Stdout: raw},
		err:     stdexec.ErrWaitDelay,
	}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: &cli.CopilotAdapter{},
		Args: []string{"copilot"}, InvocationContext: cli.ContextAutonomousHeadless,
		CLI: "copilot",
	}, runner, &mockLogger{})
	if !errors.Is(err, stdexec.ErrWaitDelay) {
		t.Fatalf("InvokeAgent() error = %v, want exec.ErrWaitDelay", err)
	}
	if got.Outcome != OutcomeFailed || got.Response != "" {
		t.Fatalf("InvokeAgent() result = %#v", got)
	}
}

func TestInvokeAgentFailsCursorStreamThatNeverEmitsResult(t *testing.T) {
	const stdout = `{"type":"system","subtype":"init","session_id":"stall-session"}` + "\n" +
		`{"type":"thinking","subtype":"delta","text":"Implementation is complete."}` + "\n" +
		`{"type":"thinking","subtype":"completed"}` + "\n"
	adapter := &cli.CursorAdapter{}
	adapter.SetResultStallGrace(15 * time.Millisecond)
	runner := &hangingCursorRunner{stdout: stdout}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := InvokeAgent(&AgentInvocation{
		Context: ctx, Adapter: adapter, Args: []string{"agent"},
		InvocationContext: cli.ContextAutonomousHeadless, CLI: "cursor",
	}, runner, &mockLogger{})
	if !errors.Is(err, cli.ErrCursorResultStall) {
		t.Fatalf("InvokeAgent() error = %v, want cursor result stall", err)
	}
	if got.Outcome != OutcomeFailed || !got.CLILaunched {
		t.Fatalf("InvokeAgent() result = %#v", got)
	}
	if got.DiscoveredSessionID != "stall-session" {
		t.Fatalf("DiscoveredSessionID = %q, want stall-session", got.DiscoveredSessionID)
	}
}

func TestInvokeAgentKeepsCursorAliveWhenResultArrives(t *testing.T) {
	const stdout = `{"type":"thinking","subtype":"completed"}` + "\n" +
		`{"type":"result","result":"done","session_id":"ok-session"}` + "\n"
	adapter := &cli.CursorAdapter{}
	adapter.SetResultStallGrace(15 * time.Millisecond)
	runner := &hangingCursorRunner{stdout: stdout, exitAfterWrite: true}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: adapter, Args: []string{"agent"},
		InvocationContext: cli.ContextAutonomousHeadless, CLI: "cursor",
	}, runner, &mockLogger{})
	if err != nil {
		t.Fatalf("InvokeAgent() error = %v, want success after result event", err)
	}
	if got.Outcome != OutcomeSuccess || got.Response != "done" || got.DiscoveredSessionID != "ok-session" {
		t.Fatalf("InvokeAgent() result = %#v", got)
	}
}

func TestInvokeAgentKeepsInterruptionOverCursorStall(t *testing.T) {
	const stdout = `{"type":"thinking","subtype":"completed"}` + "\n"
	adapter := &cli.CursorAdapter{}
	adapter.SetResultStallGrace(15 * time.Millisecond)
	runner := &hangingCursorRunner{stdout: stdout, interruptedDuringCleanup: true}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: adapter, Args: []string{"agent"},
		InvocationContext: cli.ContextAutonomousHeadless, CLI: "cursor",
	}, runner, &mockLogger{})
	if !errors.Is(err, ErrRunInterrupted) {
		t.Fatalf("InvokeAgent() error = %v, want run interrupted", err)
	}
	if got.Outcome != OutcomeAborted || got.Crashed {
		t.Fatalf("InvokeAgent() result = %#v, want aborted without crash", got)
	}
}

type hangingCursorRunner struct {
	stdout         string
	exitAfterWrite bool
	// interruptedDuringCleanup reports a shutdown signal that arrived while
	// the stalled agent's process group was being cleaned up.
	interruptedDuringCleanup bool
}

func (*hangingCursorRunner) RunShell(string, bool, string) (ProcessResult, error) {
	return ProcessResult{}, nil
}
func (*hangingCursorRunner) RunScript(string, []byte, bool, string) (ProcessResult, error) {
	return ProcessResult{}, nil
}
func (r *hangingCursorRunner) RunAgent(options *AgentProcessOptions) (ProcessResult, error) {
	options.NotifyStarted()
	if options.StdoutWrapper != nil {
		writer := options.StdoutWrapper(io.Discard)
		_, _ = writer.Write([]byte(r.stdout))
		if closer, ok := writer.(io.Closer); ok {
			if r.exitAfterWrite {
				_ = closer.Close()
			}
		}
	}
	if r.exitAfterWrite {
		return ProcessResult{Started: true, ExitCode: 0, Stdout: r.stdout}, nil
	}
	select {
	case <-options.Context.Done():
		err := context.Cause(options.Context)
		if r.interruptedDuringCleanup {
			err = errors.Join(ErrRunInterrupted, err)
		}
		return ProcessResult{Started: true, ExitCode: -1, Stdout: r.stdout}, err
	case <-time.After(3 * time.Second):
		return ProcessResult{Started: true, ExitCode: -1, Stdout: r.stdout}, errors.New("cursor child was left running")
	}
}

func TestInvokeAgentPreservesCopilotWaitDelayWithoutTerminalResult(t *testing.T) {
	runner := &invocationRecordingRunner{
		options: make(chan AgentProcessOptions, 1),
		result: ProcessResult{
			Started: true, ExitCode: -1,
			Stdout: `{"type":"session.task_complete","data":{"summary":"possibly truncated","success":true}}` + "\n",
		},
		err: stdexec.ErrWaitDelay,
	}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: &cli.CopilotAdapter{},
		Args: []string{"copilot"}, InvocationContext: cli.ContextAutonomousHeadless,
		CLI: "copilot",
	}, runner, &mockLogger{})
	if !errors.Is(err, stdexec.ErrWaitDelay) {
		t.Fatalf("InvokeAgent() error = %v, want exec.ErrWaitDelay", err)
	}
	if got.Outcome != OutcomeFailed || got.Response != "" {
		t.Fatalf("InvokeAgent() result = %#v", got)
	}
}

func (r *invocationRecordingRunner) RunScript(string, []byte, bool, string) (ProcessResult, error) {
	return ProcessResult{}, nil
}

func TestInvokeAgentReturnsTypedInvocationEvidence(t *testing.T) {
	started := time.Date(2026, time.July, 20, 12, 0, 0, 0, time.UTC)
	finished := started.Add(3 * time.Second)
	times := []time.Time{started, finished}
	now := func() time.Time {
		value := times[0]
		times = times[1:]
		return value
	}
	runner := &invocationRecordingRunner{
		options: make(chan AgentProcessOptions, 1),
		result:  ProcessResult{ExitCode: 0, Stdout: "raw", Stderr: "warning"},
	}

	got, err := InvokeAgent(&AgentInvocation{
		Context: context.Background(), Adapter: &invocationTestAdapter{},
		Args: []string{"test-agent", "run"}, Env: []string{"TEST_VALUE=one"},
		DropEnv: []string{"OLD_VALUE"}, Workdir: "/tmp/work", Prefix: "parent/call:1",
		StdoutWrapper:     func(w io.Writer) io.Writer { return w },
		StderrWrapper:     func(w io.Writer) io.Writer { return w },
		InvocationContext: cli.ContextAutonomousHeadless,
		CLI:               "test", Model: "test-model", SessionID: "preset-session",
		SessionResumed: true, Now: now,
	}, runner, &mockLogger{})
	if err != nil {
		t.Fatalf("InvokeAgent() error = %v", err)
	}
	want := AgentInvocationResult{
		Outcome: OutcomeSuccess, Response: "filtered:raw",
		Stdout: "raw", Stderr: "warning", ExitCode: 0,
		CLI: "test", Model: "test-model", SessionID: "preset-session",
		DiscoveredSessionID: "discovered-session", SessionResumed: true,
		Usage: model.UsageRecord{
			Status: model.UsageCollected, CLI: "test", Model: "test-model", Source: "test",
			Identity: model.InvocationIdentity{
				RequestedCLI: "test", RequestedModel: "test-model", EffectiveCLI: "test", EffectiveModel: "test-model",
				ModelSource: model.IdentitySourceInvocation,
			},
			Tokens: model.TokenCounts{model.TokenInput: 12},
		},
		EstimatedCostUSD: float64Pointer(0.25),
		StartedAt:        started, FinishedAt: finished, Duration: 3 * time.Second,
		CLILaunched: true,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("InvokeAgent() mismatch (-want +got):\n%s", diff)
	}

	processOptions := <-runner.options
	if diff := cmp.Diff([]string{"test-agent", "run"}, processOptions.Args); diff != "" {
		t.Fatalf("process args mismatch (-want +got):\n%s", diff)
	}
	if processOptions.Context == nil || processOptions.Workdir != "/tmp/work" || processOptions.Prefix != "parent/call:1" {
		t.Fatalf("process options = %#v", processOptions)
	}
	wantDropEnv := append([]string{"OLD_VALUE"}, control.EnvironmentVariables()...)
	if diff := cmp.Diff(wantDropEnv, processOptions.DropEnv); diff != "" {
		t.Fatalf("process environment removals mismatch (-want +got):\n%s", diff)
	}
}

func TestInvokeAgentOverlappingCallsKeepProcessOptionsIsolated(t *testing.T) {
	firstContext, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	secondContext, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	runner := &isolatingInvocationRunner{
		started: make(chan AgentProcessOptions, 2),
		release: map[string]chan struct{}{"first": make(chan struct{}), "second": make(chan struct{})},
	}
	type completedInvocation struct {
		prefix string
		result AgentInvocationResult
		err    error
	}
	done := make(chan completedInvocation, 2)
	wrapper := func(tag string) func(io.Writer) io.Writer {
		return func(writer io.Writer) io.Writer {
			return &taggingWriter{tag: tag, writer: writer}
		}
	}

	invoke := func(input AgentInvocation) {
		result, err := InvokeAgent(&input, runner, &mockLogger{})
		done <- completedInvocation{prefix: input.Prefix, result: result, err: err}
	}
	go invoke(AgentInvocation{
		Context: firstContext, Adapter: &invocationTestAdapter{}, Args: []string{"first"},
		Env: []string{"VALUE=first"}, Workdir: "/first", Prefix: "first",
		StdoutWrapper: wrapper("first:"), StderrWrapper: wrapper("first-err:"),
		InvocationContext: cli.ContextAutonomousHeadless, CLI: "test",
	})
	go invoke(AgentInvocation{
		Context: secondContext, Adapter: &invocationTestAdapter{}, Args: []string{"second"},
		Env: []string{"VALUE=second"}, Workdir: "/second", Prefix: "second",
		StdoutWrapper: wrapper("second:"), StderrWrapper: wrapper("second-err:"),
		InvocationContext: cli.ContextAutonomousHeadless, CLI: "test",
	})

	byPrefix := make(map[string]AgentProcessOptions)
	for range 2 {
		options := <-runner.started
		byPrefix[options.Prefix] = options
	}
	if diff := cmp.Diff([]string{"VALUE=first"}, byPrefix["first"].Env); diff != "" {
		t.Fatalf("first environment mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"VALUE=second"}, byPrefix["second"].Env); diff != "" {
		t.Fatalf("second environment mismatch (-want +got):\n%s", diff)
	}
	if byPrefix["first"].Context != firstContext || byPrefix["second"].Context != secondContext {
		t.Fatal("invocation contexts crossed between overlapping calls")
	}
	for prefix, want := range map[string]string{"first": "first:x", "second": "second:x"} {
		var output bytes.Buffer
		_, _ = byPrefix[prefix].StdoutWrapper(&output).Write([]byte("x"))
		if output.String() != want {
			t.Fatalf("%s output wrapper produced %q, want %q", prefix, output.String(), want)
		}
	}

	cancelFirst()
	close(runner.release["second"])
	completed := map[string]completedInvocation{}
	for range 2 {
		result := <-done
		completed[result.prefix] = result
	}
	if completed["first"].err != context.Canceled || completed["first"].result.CLILaunched != true {
		t.Fatalf("first completion = %#v", completed["first"])
	}
	if completed["second"].err != nil || completed["second"].result.Response != "filtered:second output" {
		t.Fatalf("second completion = %#v", completed["second"])
	}
}

func TestInvokeAgentOverlappingDirectCallsKeepCancellationIsolated(t *testing.T) {
	firstContext, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	secondContext, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	release := map[string]chan struct{}{"/first": make(chan struct{}), "/second": make(chan struct{})}
	started := make(chan directRunOptions, 2)
	oldRunner := interactiveRunnerFn
	interactiveRunnerFn = func(_ []string, options directRunOptions) (interactive.DirectResult, error) {
		started <- options
		select {
		case <-options.context.Done():
			return interactive.DirectResult{Started: true}, options.context.Err()
		case <-release[options.workdir]:
			return interactive.DirectResult{Started: true, Completed: true}, nil
		}
	}
	defer func() { interactiveRunnerFn = oldRunner }()

	type completion struct {
		workdir string
		result  AgentInvocationResult
		err     error
	}
	completed := make(chan completion, 2)
	invoke := func(ctx context.Context, workdir string) {
		result, err := InvokeAgent(&AgentInvocation{
			Context: ctx, Adapter: &invocationTestAdapter{}, Args: []string{"agent"},
			Workdir: workdir, InvocationContext: cli.ContextAutonomousInteractive, CLI: "test",
		}, &invocationRecordingRunner{options: make(chan AgentProcessOptions, 1)}, &mockLogger{})
		completed <- completion{workdir: workdir, result: result, err: err}
	}
	go invoke(firstContext, "/first")
	go invoke(secondContext, "/second")

	contexts := make(map[string]context.Context)
	for range 2 {
		options := <-started
		contexts[options.workdir] = options.context
	}
	if contexts["/first"] != firstContext || contexts["/second"] != secondContext {
		t.Fatal("direct invocation contexts crossed between overlapping calls")
	}
	cancelFirst()
	close(release["/second"])

	byWorkdir := make(map[string]completion)
	for range 2 {
		item := <-completed
		byWorkdir[item.workdir] = item
	}
	if !errors.Is(byWorkdir["/first"].err, context.Canceled) || !byWorkdir["/first"].result.CLILaunched {
		t.Fatalf("first completion = %#v", byWorkdir["/first"])
	}
	if byWorkdir["/second"].err != nil || byWorkdir["/second"].result.Outcome != OutcomeSuccess {
		t.Fatalf("second completion = %#v", byWorkdir["/second"])
	}
}

type taggingWriter struct {
	tag    string
	writer io.Writer
}

func (w *taggingWriter) Write(data []byte) (int, error) {
	if _, err := io.WriteString(w.writer, w.tag); err != nil {
		return 0, err
	}
	return w.writer.Write(data)
}

func float64Pointer(value float64) *float64 { return &value }

func TestBuildAgentEnvironmentRemovesAndOverridesByName(t *testing.T) {
	base := []string{"KEEP=one", "DROP=old", "OVERRIDE=old"}
	got := BuildAgentEnvironment(base, []string{"DROP"}, []string{"OVERRIDE=new", "ADD=value"})
	want := []string{"KEEP=one", "OVERRIDE=new", "ADD=value"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("BuildAgentEnvironment() mismatch (-want +got):\n%s", diff)
	}
}

func TestInvokeAgentContextRequiresLaunch(t *testing.T) {
	runner := &invocationRecordingRunner{options: make(chan AgentProcessOptions, 1), err: errors.New("launch failed")}
	got, err := InvokeAgent(&AgentInvocation{Context: context.Background(), Adapter: &cli.ClaudeAdapter{}, Args: []string{"claude"}, CLI: "claude", InvocationContext: cli.ContextAutonomousHeadless}, runner, &mockLogger{})
	if err == nil || got.CLILaunched {
		t.Fatal("expected launch failure")
	}
	if got.Usage.Context != nil {
		t.Fatalf("unlaunched attempt has context: %+v", got.Usage.Context)
	}
}

func TestInvokeAgentFailedAttemptRetainsContext(t *testing.T) {
	stdout := `{"type":"assistant","message":{"id":"main","model":"opus","usage":{"input_tokens":10,"cache_read_input_tokens":20,"cache_creation_input_tokens":30}}}`
	runner := &invocationRecordingRunner{options: make(chan AgentProcessOptions, 1), result: ProcessResult{Started: true, ExitCode: 1, Stdout: stdout}, err: errors.New("exit 1")}
	got, err := InvokeAgent(&AgentInvocation{Context: context.Background(), Adapter: &cli.ClaudeAdapter{}, Args: []string{"claude"}, CLI: "claude", InvocationContext: cli.ContextAutonomousHeadless}, runner, &mockLogger{})
	if err == nil || !got.CLILaunched {
		t.Fatal("expected failed launched attempt")
	}
	c := got.Usage.Context
	if c == nil || c.Status != model.ContextAvailable || c.PeakContext == nil || *c.PeakContext != 60 {
		t.Fatalf("failed attempt lost context %+v", c)
	}
	if got.Usage.Status != model.UsageUnavailable {
		t.Fatal("context must be independent of result usage")
	}
}
