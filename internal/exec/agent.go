package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	stdexec "os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/mattn/go-isatty"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/cli"
	"github.com/codagent/agent-runner/internal/config"
	"github.com/codagent/agent-runner/internal/control"
	"github.com/codagent/agent-runner/internal/discovery"
	"github.com/codagent/agent-runner/internal/engine"
	"github.com/codagent/agent-runner/internal/intakeroute"
	"github.com/codagent/agent-runner/internal/interactive"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/session"
	"github.com/codagent/agent-runner/internal/textfmt"
	"github.com/codagent/agent-runner/internal/usersettings"
	builtinworkflows "github.com/codagent/agent-runner/workflows"
)

var interactiveRunnerFn = runDirectInteractive
var osExecutableFn = os.Executable

type directRunOptions struct {
	context    context.Context
	workdir    string
	invocation *directInvocation
}

type directInvocation struct {
	usageCollector    cli.InteractiveUsageCollector
	usagePlan         cli.InteractiveUsagePlan
	ctx               *model.ExecutionContext
	stepID            string
	cliName           string
	sessionID         string
	probe             cli.TurnDurabilityProbe
	spawnEnv          []string
	dropEnv           []string
	resolveSessionID  func() string
	agentCallEligible bool
	agentCallHandler  control.AgentCallHandler
	routeEligible     bool
	routeStore        control.RouteStore
	routeValidation   *intakeroute.ValidateOptions
	onStarted         func()
}

type intakeHandoffDelivery struct {
	ctx     *model.ExecutionContext
	claimed bool
	started atomic.Bool
}

var isStdinTerminal = func() bool {
	return isatty.IsTerminal(os.Stdin.Fd())
}

// autonomyPreamble is prepended to autonomous prompts to reinforce autonomous behavior.
const autonomyPreamble = "You are running autonomously with no human in the loop. " +
	"Do not stop to ask for confirmation or clarification. " +
	"Do not say things like \"let me know\", \"ready when you are\", or \"shall I proceed\". " +
	"Make decisions and complete the entire task.\n\n"

// stepProfileName returns the agent profile name associated with the step's
// session strategy: the step's Agent for session:new, the declared agent for
// a named session, or the session-originating step's profile for resume/inherit.
// Returns empty when the profile cannot be determined (e.g. no prior session).
func stepProfileName(step *model.Step, ctx *model.ExecutionContext) string {
	switch {
	case step.Session == model.SessionNew:
		return step.Agent
	case model.IsNamedSession(step.Session):
		return ctx.NamedSessionDecls[string(step.Session)]
	default: // resume / inherit
		if ctx.LastSessionStepID == "" {
			return ""
		}
		return ctx.SessionProfiles[ctx.LastSessionStepID]
	}
}

// resolveStepProfile resolves the agent profile for the given step.
// For session:new steps, it resolves from step.Agent. For resume/inherit, it
// looks up the profile name from the session-originating step.
// Step-level overrides (Mode, Model, CLI) are applied on top of the profile.
func resolveStepProfile(step *model.Step, ctx *model.ExecutionContext) (*config.ResolvedAgent, error) {
	cfg, _ := ctx.ProfileStore.(*config.Config)
	var resolved *config.ResolvedAgent
	if cfg == nil {
		// No profile store — return a minimal profile using step-level values.
		resolved = &config.ResolvedAgent{
			DefaultMode: string(step.Mode),
			CLI:         step.CLI,
			Model:       step.Model,
		}
	} else {
		profileName := stepProfileName(step, ctx)
		if profileName == "" {
			if model.IsNamedSession(step.Session) {
				return nil, fmt.Errorf("no declaration found for named session %q", step.Session)
			}
			return nil, fmt.Errorf("no profile found for session-originating step %q", ctx.LastSessionStepID)
		}

		var err error
		resolved, err = cfg.Resolve(profileName)
		if err != nil {
			return nil, fmt.Errorf("resolving profile %q: %w", profileName, err)
		}
	}

	// Apply step-level overrides.
	if step.Mode != "" {
		resolved.DefaultMode = string(step.Mode)
	}
	if step.Model != "" {
		resolved.Model = step.Model
	}
	if step.CLI != "" {
		resolved.CLI = step.CLI
	}
	if override := ctx.AgentOverride; override != nil {
		if override.Model != "" {
			resolved.Model = override.Model
		}
		if override.CLI != "" {
			resolved.CLI = override.CLI
		}
	}

	return resolved, nil
}

// failAgentStepForControlError records a runner-control setup failure as an
// agent crash, since the session could not run, and emits the step end.
func failAgentStepForControlError(ctx *model.ExecutionContext, step *model.Step, prefix string, startTime time.Time, cliName, sessionID string, invocationContext cli.InvocationContext, isResume bool, controlErr error) (StepOutcome, error) {
	identity := executionIdentity(ctx, step, "step", 0, false, cliName, sessionID)
	recordAgentCrash(ctx, step, prefix, attemptForIdentity(ctx, &identity), nil, controlErr)
	extraction := cli.UsageExtraction{Usage: defaultAgentUsage(cliName, invocationContext.IsHeadless())}
	emitAgentEnd(ctx, prefix, startTime, step, cliName, sessionID, invocationContext, isResume, false, "", OutcomeFailed, "", controlErr.Error(), nil, controlErr, &extraction, nil)
	return OutcomeFailed, controlErr
}

// ExecuteAgentStep runs an agent step using the resolved CLI adapter.
func ExecuteAgentStep(
	step *model.Step,
	ctx *model.ExecutionContext,
	runner ProcessRunner,
	log Logger,
) (StepOutcome, error) {
	if step.Prompt == "" {
		return OutcomeFailed, nil
	}
	ctx.Crashes.PruneReexecuted(stepPath(ctx, step), ctx.ExecutionSessionID)
	agentCallEligible := step.HasTool(model.RunnerToolCallAgent)
	routeEligible := isRouteEligible(step, ctx)

	prefix := audit.BuildPrefix(nestingToAudit(ctx), step.ID)
	startTime := time.Now()
	profile, profileErr := resolveStepProfile(step, ctx)
	if profileErr != nil {
		emitAgentFailure(ctx, prefix, startTime, "", step, profileErr.Error(), log)
		return OutcomeFailed, nil
	}
	EmitAgentDeprecations(ctx, log, profile.Deprecations)

	mode := resolveModeFromProfile(step, profile)

	intakeDelivery := newIntakeHandoffDelivery(ctx)
	defer intakeDelivery.Finish()
	prompt, enrichment, err := buildAgentPrompt(step, ctx, intakeDelivery.claimed)
	if err != nil {
		emitAgentFailure(ctx, prefix, startTime, string(mode), step, err.Error(), log)
		return OutcomeFailed, nil
	}

	adapter, cliName, sessionID, isResume, err := resolveAdapterAndSession(step, ctx, profile)
	if err != nil {
		emitAgentFailure(ctx, prefix, startTime, string(mode), step, err.Error(), log)
		return OutcomeFailed, nil
	}

	invocationContext, contextErr := resolveInvocationContext(step, mode, ctx, cliName, log)
	if contextErr != nil {
		emitAgentFailure(ctx, prefix, startTime, string(mode), step, contextErr.Error(), log)
		return OutcomeFailed, nil
	}

	if modeErr := validateAgentInvocationContext(adapter, invocationContext, cliName, step.ID); modeErr != nil {
		emitAgentFailure(ctx, prefix, startTime, string(mode), step, modeErr.Error(), log)
		return OutcomeFailed, nil
	}

	args, spawnEnv, resolvedModel, argsErr := buildStepInvocation(step, ctx, profile, adapter, prompt, enrichment, sessionID, isResume, invocationContext)
	if argsErr != nil {
		emitAgentPreStartFailure(ctx, prefix, startTime, step, argsErr.Error(), log)
		return OutcomeFailed, nil
	}

	emitAgentStart(ctx, prefix, startTime, prompt, mode, step, sessionID, cliName, resolvedModel, enrichment)

	// Bind the run-scoped endpoint before releasing the terminal lease.
	if controlErr := ensureRunnerControl(ctx, invocationContext, agentCallEligible); controlErr != nil {
		return failAgentStepForControlError(ctx, step, prefix, startTime, cliName, sessionID, invocationContext, isResume, controlErr)
	}

	callHandler, spawnEnv, deactivate, controlErr := prepareAgentCallRuntime(
		agentCallEligible, invocationContext, step, ctx, adapter, runner, log,
		cliName, sessionID, prefix, spawnEnv,
	)
	if controlErr != nil {
		return failAgentStepForControlError(ctx, step, prefix, startTime, cliName, sessionID, invocationContext, isResume, controlErr)
	}
	if deactivate != nil {
		defer deactivate()
	}

	if invocationContext == cli.ContextExternalUser {
		return executeExternalUser(step, ctx, runner, log, adapter, profile, args, spawnEnv, cliName, sessionID, isResume, prefix, startTime, callHandler, intakeDelivery.Started)
	}
	// Persist knowable session IDs before spawn so interruption cannot orphan
	// the native session. CLI-assigned IDs are stored after discovery instead.
	recordSessionOnSpawn(step, ctx, sessionID)

	invocation, runErr := InvokeAgent(buildWorkflowAgentInvocation(
		step, ctx, adapter, args, spawnEnv, prefix, invocationContext, cliName, resolvedModel, profile.Effort, sessionID, isResume, log,
		buildWorkflowDirectInvocation(step, ctx, adapter, cliName, sessionID, spawnEnv, agentCallEligible, callHandler, routeEligible),
		intakeDelivery.Started,
	), runner, log)
	if runErr == nil && invocation.Outcome == OutcomeSuccess {
		if pending := callHandler.UncollectedCalls(); len(pending) > 0 {
			failAgentStepForUncollectedCalls(&invocation, pending)
		}
	}
	if runErr == nil {
		if step.Capture != "" {
			captureAgentResponse(step, ctx, invocation.Response)
		}
		if step.Session == model.SessionNew || model.IsNamedSession(step.Session) {
			ctx.LastSessionStepID = step.ID
			if profile := stepProfileName(step, ctx); profile != "" {
				ctx.SessionProfiles[step.ID] = profile
			}
		}
	}
	return finishAgentStep(ctx, prefix, startTime, step, cliName, sessionID, invocationContext, isResume, &invocation, runErr, log, callHandler)
}

// failAgentStepForUncollectedCalls turns a parent that ended its turn with a
// child still running into a step failure. Attempt teardown kills that child,
// so its evidence never lands, and recording the step as a success lets later
// steps consume output that was never written.
func failAgentStepForUncollectedCalls(invocation *AgentInvocationResult, callIDs []string) {
	message := fmt.Sprintf(
		"parent ended with %d agent call(s) still running (%s); each child was canceled and its result was never collected",
		len(callIDs), strings.Join(callIDs, ", "),
	)
	invocation.Outcome = OutcomeFailed
	if strings.TrimSpace(invocation.Stderr) == "" {
		invocation.Stderr = message
		return
	}
	invocation.Stderr = invocation.Stderr + "\n" + message
}

func finishAgentStep(
	ctx *model.ExecutionContext,
	prefix string,
	startTime time.Time,
	step *model.Step,
	cliName, sessionID string,
	invocationContext cli.InvocationContext,
	isResume bool,
	invocation *AgentInvocationResult,
	runErr error,
	log Logger,
	callHandler *AgentCallHandler,
) (StepOutcome, error) {
	discoveredID := storeDiscoveredSession(step, ctx, invocation.DiscoveredSessionID, log)
	resolvedSessionID := discoveredID
	if resolvedSessionID == "" {
		resolvedSessionID = sessionID
	}
	identity := executionIdentity(ctx, step, "step", 0, invocation.CLILaunched, cliName, resolvedSessionID)
	attempt := attemptForIdentity(ctx, &identity)
	extraction := cli.UsageExtraction{Usage: invocation.Usage, EstimatedCostUSD: invocation.EstimatedCostUSD, CostUnavailableReason: invocation.CostUnavailableReason, CostReportError: invocation.CostReportError}
	if invocation.Crashed {
		recordAgentCrash(ctx, step, prefix, attempt, invocation, runErr)
	}
	emitAgentEnd(ctx, prefix, startTime, step, cliName, sessionID, invocationContext, isResume, invocation.CLILaunched, discoveredID, invocation.Outcome, invocation.Response, invocation.Stderr, &invocation.ExitCode, runErr, &extraction, invocation.UsageError)
	if runErr == nil {
		publishLastAgentExecution(ctx, prefix, attempt, invocation.Response, callHandler)
	}
	// An interrupted run stops cleanly; returning the error would fail it.
	if errors.Is(runErr, ErrRunInterrupted) {
		return invocation.Outcome, nil
	}
	return invocation.Outcome, runErr
}

// attemptForIdentity reports the attempt number the audit pipeline will
// stamp on identity's step_end. Falls back to identity.Attempt (0 in tests
// without a real metrics collector) when the configured audit logger does
// not expose attempt prediction.
func attemptForIdentity(ctx *model.ExecutionContext, identity *model.ExecutionIdentity) int {
	if provider, ok := ctx.AuditLogger.(interface {
		AttemptFor(*model.ExecutionIdentity) int
	}); ok {
		return provider.AttemptFor(identity)
	}
	return identity.Attempt
}

// publishLastAgentExecution records the just-completed agent step as the
// guarded execution for later checks in this scope, including the final
// responses of any agent calls it made.
func publishLastAgentExecution(ctx *model.ExecutionContext, prefix string, attempt int, response string, callHandler *AgentCallHandler) {
	record := &model.AgentExecutionRecord{
		Ref:      model.ExecutionRef{Prefix: prefix, Attempt: attempt},
		Response: response,
	}
	if callHandler != nil {
		record.CallResponses = callHandler.CollectedCallResponses()
	}
	ctx.LastAgentExecution = record
}

func captureAgentResponse(step *model.Step, ctx *model.ExecutionContext, response string) {
	captured := strings.TrimSuffix(response, "\r\n")
	captured = strings.TrimSuffix(captured, "\n")
	value := model.NewCapturedString(captured)
	ctx.CapturedVariables[step.Capture] = value
	recordPullRequestCapture(ctx, step.ID, step.Capture, value)
}

func buildWorkflowAgentInvocation(
	step *model.Step,
	ctx *model.ExecutionContext,
	adapter cli.Adapter,
	args, spawnEnv []string,
	prefix string,
	invocationContext cli.InvocationContext,
	cliName, resolvedModel, resolvedEffort, sessionID string,
	isResume bool,
	log Logger,
	direct *directInvocation,
	onStarted func(),
) *AgentInvocation {
	return &AgentInvocation{
		Context: context.Background(), Adapter: adapter, Args: args,
		Env: spawnEnv, DropEnv: cli.DropSpawnEnvVars(adapter),
		Workdir: step.Workdir, Prefix: prefix,
		InvocationContext: invocationContext, CLI: cliName, Model: resolvedModel,
		Effort:    resolvedEffort,
		SessionID: sessionID, SessionResumed: isResume,
		Log: log, SuspendHook: ctx.SuspendHook, ResumeHook: ctx.ResumeHook,
		OnStarted: onStarted, direct: direct,
	}
}

func prepareAgentCallRuntime(
	eligible bool,
	invocationContext cli.InvocationContext,
	step *model.Step,
	ctx *model.ExecutionContext,
	adapter cli.Adapter,
	runner ProcessRunner,
	log Logger,
	cliName, sessionID, prefix string,
	spawnEnv []string,
) (handler *AgentCallHandler, env []string, deactivate func(), err error) {
	if !eligible {
		return nil, spawnEnv, nil, nil
	}
	if ctx.ProjectRoot == "" || ctx.WorkingDir == "" {
		return nil, spawnEnv, nil, errors.New("agent-call project root is unavailable")
	}
	parentWorkdir, workdirErr := resolveAgentCallWorkdir(ctx.ProjectRoot, ctx.WorkingDir, step.Workdir)
	if workdirErr != nil {
		return nil, spawnEnv, nil, fmt.Errorf("resolve parent workdir: %w", workdirErr)
	}
	parentNamedSession := ""
	if model.IsNamedSession(step.Session) {
		parentNamedSession = string(step.Session)
	}
	spawnTime := time.Now()
	parentIdentity := executionIdentity(ctx, step, "step", 0, false, "", "")
	options := &AgentCallHandlerOptions{
		Context: ctx, Runner: runner, Log: log, Eligible: true,
		Parent: AgentCallParent{
			CLI: cliName, SessionID: sessionID, NamedSession: parentNamedSession,
			Worktree: ctx.ProjectRoot, Workdir: parentWorkdir, Prefix: prefix,
			Attempt: attemptForIdentity(ctx, &parentIdentity),
		},
	}
	if notifier, ok := runner.(AgentCallLifecycleNotifier); ok {
		options.OnAccepted = func(call AgentCallAccepted) { notifier.NotifyAgentCallAccepted(&call) }
		options.OnFinished = func(call AgentCallAccepted) { notifier.NotifyAgentCallFinished(&call) }
	}
	handler = NewAgentCallHandler(options)
	handler.options.Parent.ResolveSessionID = func() string {
		return discoverParentSessionID(adapter, spawnTime, parentWorkdir, handler)
	}
	if !invocationContext.IsHeadless() || invocationContext == cli.ContextExternalUser {
		return handler, spawnEnv, nil, nil
	}
	server, err := controlServerForContext(ctx)
	if err != nil {
		return nil, spawnEnv, nil, err
	}
	attempt := server.ActivateAttempt(context.Background(), step.ID, control.AttemptOptions{
		AgentCallEligible: true, AgentCallHandler: handler,
	})
	handler.options.AttemptContext = attempt.Context
	return handler, append(spawnEnv, attempt.Environment()...), server.Deactivate, nil
}

func buildWorkflowDirectInvocation(
	step *model.Step,
	ctx *model.ExecutionContext,
	adapter cli.Adapter,
	cliName, sessionID string,
	spawnEnv []string,
	agentCallEligible bool,
	agentCallHandler control.AgentCallHandler,
	routeEligible bool,
) *directInvocation {
	spawnTime := time.Now()
	probe, _ := adapter.(cli.TurnDurabilityProbe)
	invocation := &directInvocation{
		ctx: ctx, stepID: step.ID, cliName: cliName, sessionID: sessionID, probe: probe,
		spawnEnv: spawnEnv, dropEnv: cli.DropSpawnEnvVars(adapter),
		resolveSessionID: func() string {
			return discoverParentSessionID(adapter, spawnTime, step.Workdir, agentCallHandler)
		},
		agentCallEligible: agentCallEligible,
		agentCallHandler:  agentCallHandler,
	}
	if routeEligible {
		invocation.routeStore = intakeroute.NewStore(ctx.SessionDir)
		invocation.routeEligible = true
		invocation.routeValidation = routeValidationOptions(ctx)
	}
	return invocation
}

func discoverParentSessionID(adapter cli.Adapter, spawnTime time.Time, workdir string, handler control.AgentCallHandler) string {
	if adapter == nil {
		return ""
	}
	return adapter.DiscoverSessionID(&cli.DiscoverOptions{
		SpawnTime: spawnTime, Workdir: workdir, ExcludeSessionIDs: agentCallChildSessionIDs(handler),
	})
}

func isRouteEligible(step *model.Step, ctx *model.ExecutionContext) bool {
	return step != nil && ctx != nil && step.HasTool(model.RunnerToolSubmitRoute) &&
		ctx.ParentContext == nil && isIntakePlanStep(step, ctx)
}

// isIntakePlanStep reports whether this is the built-in intake conversation.
// Unlike route eligibility it does not require the tool declaration or the
// top-level position, because how the conversation opens does not depend on
// whether this particular attempt may seal a route.
func isIntakePlanStep(step *model.Step, ctx *model.ExecutionContext) bool {
	return step != nil && ctx != nil &&
		builtinworkflows.IsIntakeRef(ctx.WorkflowFile) && step.ID == builtinworkflows.IntakeStepID
}

func routeValidationOptions(ctx *model.ExecutionContext) *intakeroute.ValidateOptions {
	if ctx == nil || ctx.SessionDir == "" {
		return nil
	}
	return &intakeroute.ValidateOptions{
		RunDir: ctx.SessionDir, ParentRunID: filepath.Base(ctx.SessionDir), IntakeWorkflow: builtinworkflows.IntakeCanonicalName,
		RequestPath: intakeroute.RequestPathFor(ctx.SessionDir),
		Catalog:     intakeroute.NewCatalog(discovery.EnumerateForProject(ctx.ProjectRoot)),
	}
}

func interactiveModeError(adapter cli.Adapter, invocationContext cli.InvocationContext) error {
	if invocationContext.IsHeadless() {
		return nil
	}
	rejector, ok := adapter.(cli.InteractiveRejector)
	if !ok {
		return nil
	}
	return rejector.InteractiveModeError()
}

func resolveInvocationContext(step *model.Step, mode model.StepMode, ctx *model.ExecutionContext, cliName string, log Logger) (cli.InvocationContext, error) {
	if mode != model.ModeAutonomous {
		if step.AutonomousBackend != "" {
			return cli.ContextAutonomousHeadless, fmt.Errorf(`"autonomous_backend" requires autonomous mode (step resolved to %s)`, mode)
		}
		if ctx.ExternalUser != nil {
			return cli.ContextExternalUser, nil
		}
		return cli.ContextInteractive, nil
	}
	backend := step.AutonomousBackend
	stepRequired := backend != ""
	if !stepRequired {
		backend = ctx.AutonomousBackend
	}
	wantsInteractive := backend == string(usersettings.BackendInteractive) || backend == string(usersettings.BackendInteractiveClaude) && cliName == "claude"
	if !wantsInteractive {
		return cli.ContextAutonomousHeadless, nil
	}
	if stepRequired {
		switch {
		case ctx.ExternalUser != nil:
			return cli.ContextAutonomousHeadless, fmt.Errorf("autonomous_backend %q requires the autonomous-interactive backend, which is not supported in external-user mode", backend)
		case step.Capture != "":
			return cli.ContextAutonomousHeadless, fmt.Errorf("autonomous_backend %q requires the autonomous-interactive backend, which cannot be combined with capture", backend)
		}
	} else if ctx.ExternalUser != nil || step.Capture != "" {
		// Inherited preferences fall back to headless. Capture requires a clean
		// stdout pipe, which direct terminal invocation cannot supply.
		return cli.ContextAutonomousHeadless, nil
	}
	if isStdinTerminal() {
		return cli.ContextAutonomousInteractive, nil
	}
	if stepRequired {
		return cli.ContextAutonomousHeadless, fmt.Errorf("autonomous_backend %q requires the autonomous-interactive backend, which needs a TTY (stdin is not a terminal)", backend)
	}
	if log != nil {
		log.Errorf("  autonomous backend requested interactive mode for %s, but stdin is not a TTY; falling back to headless\n", cliName)
	}
	return cli.ContextAutonomousHeadless, nil
}

// ResolveAgentInvocationContext returns the effective adapter invocation context
// for an agent step after profile and backend settings are applied.
func ResolveAgentInvocationContext(step *model.Step, ctx *model.ExecutionContext) cli.InvocationContext {
	profile, err := resolveStepProfile(step, ctx)
	if err != nil {
		if step.Mode == model.ModeAutonomous {
			return cli.ContextAutonomousHeadless
		}
		return cli.ContextInteractive
	}
	mode := resolveModeFromProfile(step, profile)
	cliName := resolveCLIName(step, profile)
	invocationContext, err := resolveInvocationContext(step, mode, ctx, cliName, nil)
	if err != nil {
		return cli.ContextAutonomousHeadless
	}
	return invocationContext
}

func resolveCLIName(step *model.Step, profile *config.ResolvedAgent) string {
	if step.CLI != "" {
		return step.CLI
	}
	if profile != nil && profile.CLI != "" {
		return profile.CLI
	}
	return "claude"
}

func resolveModeFromProfile(step *model.Step, profile *config.ResolvedAgent) model.StepMode {
	if step.Mode != "" {
		return step.Mode
	}
	if profile != nil && profile.DefaultMode != "" {
		return model.StepMode(profile.DefaultMode)
	}
	return model.ModeInteractive
}

// resolveAdapterAndSession returns the CLI adapter, name, session ID, and
// whether the session is a resume (vs. fresh). For fresh Claude sessions, a
// new UUID is generated so the runner knows the session ID deterministically.
func resolveAdapterAndSession(
	step *model.Step, ctx *model.ExecutionContext, profile *config.ResolvedAgent,
) (adapter cli.Adapter, cliName, sessionID string, isResume bool, err error) {
	cliName = resolveCLIName(step, profile)
	adapter, err = cli.Get(cliName)
	if err != nil {
		return nil, cliName, "", false, err
	}

	sessionID, resolveErr := resolveSessionID(step, ctx)
	if resolveErr != nil {
		return nil, cliName, "", false, resolveErr
	}
	isResume = sessionID != ""

	// Re-entering a session:new step on workflow resume: the session ID was
	// persisted by recordSessionOnSpawn before the prior run aborted. Reuse
	// the persisted ID (instead of generating a fresh UUID and orphaning the
	// original) — but only for adapters that can confirm whether the session
	// actually got established on disk. When it did, attach via --resume;
	// when it didn't (pre-spawn crash), re-pass the same deterministic ID as
	// a preset so the CLI creates the session with that ID on this attempt.
	// Adapters without cli.SessionStore retain the original fresh-session
	// behavior to avoid resuming sessions whose existence can't be verified.
	if !isResume && step.Session == model.SessionNew {
		if persisted := ctx.SessionIDs[step.ID]; persisted != "" {
			if store, ok := adapter.(cli.SessionStore); ok {
				sessionID = persisted
				isResume = store.SessionExists(persisted, step.Workdir)
			}
		}
	}

	// Named sessions can hit the same pre-spawn abort case as session:new:
	// recordSessionOnSpawn flushes NamedSessions before the CLI has necessarily
	// created its transcript. If we are re-entering that same step and the
	// adapter can prove the transcript is absent, pass the persisted ID as a
	// fresh session ID instead of resuming a conversation that does not exist.
	if isResume && model.IsNamedSession(step.Session) {
		if persisted := ctx.SessionIDs[step.ID]; persisted != "" && persisted == sessionID {
			if store, ok := adapter.(cli.SessionStore); ok && !store.SessionExists(persisted, step.Workdir) {
				isResume = false
			}
		}
	}

	// For fresh Claude sessions, generate a UUID upfront so the adapter can
	// pass it via --session-id and DiscoverSessionID can return it. Skip
	// generation when sessionID is already populated — e.g. a persisted
	// session:new ID we're re-establishing after a pre-spawn crash.
	if !isResume && sessionID == "" && cliName == "claude" {
		sessionID = uuid.New().String()
	}

	return adapter, cliName, sessionID, isResume, nil
}

// buildStepInvocation constructs the CLI invocation args, the adapter's
// process-local spawn environment, and the resolved model for an agent step.
// Construction failures (e.g. a required completion integration that cannot
// be materialized) surface before the CLI is spawned.
func buildStepInvocation(
	step *model.Step,
	ctx *model.ExecutionContext,
	profile *config.ResolvedAgent,
	adapter cli.Adapter,
	prompt, enrichment, sessionID string,
	isResume bool,
	invocationContext cli.InvocationContext,
) (args, spawnEnv []string, resolvedModel string, err error) {
	completionExecutable, err := completionExecutableForContext(invocationContext)
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve completion executable: %w", err)
	}
	input := buildAdapterInput(step, ctx, profile, adapter, prompt, enrichment, sessionID, isResume, invocationContext, completionExecutable)
	if step.HasTool(model.RunnerToolCallAgent) {
		executable := completionExecutable
		if executable == "" {
			executable, err = agentRunnerExecutable()
			if err != nil {
				return nil, nil, "", fmt.Errorf("resolve agent-call executable: %w", err)
			}
		}
		input.RunnerIntegration = &cli.RunnerIntegration{AgentCall: &cli.MCPServerCommand{
			Executable: executable, Args: []string{"internal", "call-agent-mcp"},
		}}
		if !input.RunnerIntegration.Valid() {
			return nil, nil, "", errors.New("agent-call invocation has an invalid Runner integration descriptor")
		}
	}
	if err := validateCompletionIntegration(&input); err != nil {
		return nil, nil, "", err
	}
	args, err = cli.BuildInvocationArgs(adapter, &input)
	if err != nil {
		return nil, nil, "", err
	}
	spawnEnv, err = cli.SpawnEnvForInvocation(adapter, &input)
	if err != nil {
		return nil, nil, "", err
	}
	resolvedModel = input.Model
	if resolvedModel == "" && profile != nil {
		resolvedModel = profile.Model
	}
	return args, spawnEnv, resolvedModel, nil
}

func buildAdapterInput(
	step *model.Step,
	ctx *model.ExecutionContext,
	profile *config.ResolvedAgent,
	adapter cli.Adapter,
	prompt, enrichment, sessionID string,
	isResume bool,
	invocationContext cli.InvocationContext,
	completionExecutable string,
) cli.BuildArgsInput {
	// Build the full prompt: [system_prompt] [step prompt] [engine enrichment]
	fullPrompt := prompt
	if profile.SystemPrompt != "" {
		fullPrompt = profile.SystemPrompt + "\n\n" + fullPrompt
	}
	if enrichment != "" {
		fullPrompt = fullPrompt + "\n\n" + enrichment
	}
	if invocationContext.IsAutonomous() {
		if !isResume {
			fullPrompt = autonomyPreamble + fullPrompt
		}
		if invocationContext == cli.ContextAutonomousInteractive {
			fullPrompt += completionInstruction(completionExecutable)
		}
	} else {
		// Intake is a conversation, not an announced step. Framing it as one
		// makes the agent open with "I'm starting the plan step", which is the
		// machinery the greeting is there to keep out of the user's way.
		// Resumed intake keeps the prefix, which tells the agent to pick up
		// where it left off; only the opening turn drops it.
		freshIntake := isIntakePlanStep(step, ctx) && !ctx.WorkflowResumed && !isResume
		prefix := ""
		if !freshIntake {
			prefix = buildStepPrefix(step.ID, ctx, ctx.WorkflowResumed, isResume)
		}
		fullPrompt = prefix + fullPrompt + completionInstruction(completionExecutable)
	}

	input := cli.BuildArgsInput{
		SessionID:      sessionID,
		Resume:         isResume,
		Model:          profile.Model,
		Effort:         profile.Effort,
		Context:        invocationContext,
		PermissionMode: usersettings.AutonomousPermissionMode(ctx.AutonomousPermissionMode),
		Workdir:        step.Workdir,
	}
	if ctx.SessionDir != "" {
		input.RunID = filepath.Base(filepath.Clean(ctx.SessionDir))
	}

	// Block AskUserQuestion in autonomous mode so the agent cannot stall
	// waiting for input. Applies to fresh and resumed autonomous sessions alike.
	if invocationContext.IsAutonomous() || invocationContext == cli.ContextExternalUser {
		input.DisallowedTools = []string{"AskUserQuestion"}
	}
	if completionExecutable != "" {
		input.CompletionCommand = &cli.CompletionCommand{Executable: completionExecutable, Args: []string{"step", "complete"}}
		input.RunnerCommands = []cli.RunnerCommand{{Kind: cli.RunnerCommandCompleteStep, Executable: completionExecutable}}
		if isRouteEligible(step, ctx) {
			input.RunnerCommands = append(input.RunnerCommands, cli.RunnerCommand{Kind: cli.RunnerCommandSubmitRoute, Executable: completionExecutable})
		}
	}

	switch {
	case invocationContext.IsHeadless() && invocationContext != cli.ContextExternalUser:
		input.Prompt = fullPrompt
	// Since Claude Code 2.1.267, --system-prompt-snapshot defaults to on and
	// records the system prompt only on the first request. Resumed sessions
	// need current step instructions in the user message. Turning the snapshot
	// off breaks prompt caching, and older Claude versions reject the flag.
	case adapter.SupportsSystemPrompt() && !isResume:
		input.SystemPrompt = fullPrompt
		switch {
		case ctx.WorkflowResumed:
			input.Prompt = fmt.Sprintf("Resume the %s step.", step.ID)
		case isIntakePlanStep(step, ctx):
			// Intake is a conversation the user drives from its first turn, so
			// it opens with a greeting rather than a step announcement.
			input.Prompt = "Let's go"
		default:
			input.Prompt = fmt.Sprintf("Let's start the %s step", step.ID)
		}
		if continueMarkerPromptNeedsRefresh(ctx.WorkflowResumed, isResume, invocationContext) {
			input.Prompt += completionInstruction(completionExecutable)
		}
	case enrichment != "" || profile.SystemPrompt != "":
		input.Prompt = "<system>\n" + fullPrompt + "\n</system>"
	default:
		input.Prompt = fullPrompt
	}

	// Clear the one-shot flag after the first agent step consumes it.
	// Walk up the parent chain so child contexts (loop iterations,
	// sub-workflows) that copied the flag at creation don't re-present it
	// on subsequent iterations via a fresh child context.
	for c := ctx; c != nil; c = c.ParentContext {
		c.WorkflowResumed = false
	}

	return input
}

func continueMarkerPromptNeedsRefresh(workflowResumed, isResume bool, invocationContext cli.InvocationContext) bool {
	return (!invocationContext.IsHeadless() || invocationContext == cli.ContextExternalUser) && (workflowResumed || isResume)
}

func completionExecutableForContext(invocationContext cli.InvocationContext) (string, error) {
	if invocationContext.IsHeadless() && invocationContext != cli.ContextExternalUser {
		return "", nil
	}
	executable, err := agentRunnerExecutable()
	if err != nil {
		return "", err
	}
	if executable == "" {
		return "", errors.New("resolved executable path is empty")
	}
	return executable, nil
}

func agentRunnerExecutable() (string, error) {
	if executable := os.Getenv("AGENT_RUNNER_EXECUTABLE"); filepath.IsAbs(executable) && isExecutableFile(executable) {
		return executable, nil
	}
	executable, err := osExecutableFn()
	if err != nil {
		return "", err
	}
	if executable == "" {
		return "", errors.New("current executable path is empty")
	}
	absolute, err := filepath.Abs(executable)
	if err != nil {
		return "", fmt.Errorf("resolve absolute executable path: %w", err)
	}
	if !isExecutableFile(absolute) {
		return "", fmt.Errorf("current executable %q is not an executable file", absolute)
	}
	return absolute, nil
}

// isExecutableFile reports whether path is an existing, executable regular
// file. A stale or bogus inherited override would otherwise silently break
// both the completion client instruction and the watchdog executable.
func isExecutableFile(path string) bool {
	info, err := os.Stat(path) // #nosec G703 -- the override is an operator-provided absolute path; this stat IS the validation gate before it is trusted.
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func completionInstruction(executable string) string {
	command := cli.CompletionCommand{Executable: executable, Args: []string{"step", "complete"}}.ShellCommand()
	if command == "" {
		return ""
	}
	return "\n\nWhen you or the user determine this step is complete, signal it through the Agent Runner control channel. You MUST run the absolute path command `" + command + "` with your shell tool. The executable path and `step complete` are separate shell words; do not quote the entire command as one word. Run that exact command with no extra arguments as the final action before finishing the current response. Do not merely say that the step is complete."
}

func validateCompletionIntegration(input *cli.BuildArgsInput) error {
	if input.Context.IsHeadless() && input.Context != cli.ContextExternalUser {
		if input.CompletionCommand != nil {
			return errors.New("headless invocation unexpectedly includes a completion command")
		}
		return nil
	}
	if input.CompletionCommand == nil || input.CompletionCommand.Executable == "" {
		return errors.New("interactive invocation is missing its completion command")
	}
	command := input.CompletionCommand.ShellCommand()
	if !strings.Contains(input.Prompt, command) && !strings.Contains(input.SystemPrompt, command) {
		return errors.New("interactive prompt does not include its completion command")
	}
	return nil
}

func runDirectInteractive(args []string, options directRunOptions) (interactive.DirectResult, error) {
	invocation := options.invocation
	if invocation == nil || invocation.ctx == nil {
		return interactive.DirectResult{}, errors.New("direct interactive runner: execution context is unavailable")
	}
	server, err := controlServerForContext(invocation.ctx)
	if err != nil {
		return interactive.DirectResult{}, err
	}
	executable, err := agentRunnerExecutable()
	if err != nil {
		return interactive.DirectResult{}, fmt.Errorf("resolve watchdog executable: %w", err)
	}
	direct := interactive.NewDirectRunner(&interactive.DirectOptions{
		UsageCollector: invocation.usageCollector, UsagePlan: invocation.usagePlan,
		Args: args, Workdir: options.workdir, StepID: invocation.stepID,
		SessionID: invocation.sessionID, CLI: invocation.cliName,
		Env: invocation.spawnEnv, DropEnv: invocation.dropEnv,
		Control: server, Probe: invocation.probe, ResolveSessionID: invocation.resolveSessionID, Foreground: true,
		AgentCallEligible: invocation.agentCallEligible, AgentCallHandler: invocation.agentCallHandler,
		RouteEligible: invocation.routeEligible, RouteStore: invocation.routeStore, RouteValidation: invocation.routeValidation,
		WatchdogExecutable: executable, Logger: invocation.ctx.AuditLogger,
		Prefix: audit.BuildPrefix(nestingToAudit(invocation.ctx), invocation.stepID),
		Persist: func(metadata *interactive.ProcessMetadata) {
			if invocation.onStarted != nil {
				invocation.onStarted()
			}
			setInteractiveAttempt(invocation.ctx, metadata)
			if invocation.ctx.FlushState != nil {
				invocation.ctx.FlushState()
			}
		},
	})
	ctx := options.context
	if ctx == nil {
		ctx = context.Background()
	}
	return direct.Run(ctx)
}

func controlServerForContext(ctx *model.ExecutionContext) (*control.ControlServer, error) {
	root := ctx
	for root.ParentContext != nil {
		root = root.ParentContext
	}
	if server, ok := root.Control.(*control.ControlServer); ok && server != nil {
		ctx.Control = server
		return server, nil
	}
	if root.SessionDir == "" {
		return nil, errors.New("create interactive control endpoint: session directory is unavailable")
	}
	proof, err := runlock.ProveHeld(root.SessionDir)
	if err != nil {
		return nil, err
	}
	server, err := control.NewControlServer(&control.ControlConfig{
		RunID: filepath.Base(root.SessionDir), RunDir: root.SessionDir,
		LockProof: proof, Logger: root.AuditLogger,
	})
	if err != nil {
		return nil, err
	}
	root.Control = server
	ctx.Control = server
	return server, nil
}

func ensureRunnerControl(ctx *model.ExecutionContext, invocationContext cli.InvocationContext, agentCallEligible bool) error {
	if invocationContext.IsHeadless() && invocationContext != cli.ContextExternalUser && !agentCallEligible {
		return nil
	}
	if ctx.SessionDir == "" {
		if agentCallEligible {
			return errors.New("create agent-call control endpoint: session directory is unavailable")
		}
		return nil
	}
	_, err := controlServerForContext(ctx)
	return err
}

func setInteractiveAttempt(ctx *model.ExecutionContext, metadata *interactive.ProcessMetadata) {
	root := ctx
	for root.ParentContext != nil {
		root = root.ParentContext
	}
	var stored *model.InteractiveAttemptMetadata
	if metadata != nil {
		stored = &model.InteractiveAttemptMetadata{
			ChildPID: metadata.ChildPID, PGID: metadata.PGID,
			StartTime: metadata.StartTime, Socket: metadata.Socket,
		}
	}
	ctx.InteractiveAttempt = stored
	root.InteractiveAttempt = stored
}

func runAgentProcess(runner ProcessRunner, adapter cli.Adapter, options *AgentProcessOptions, invocationContext cli.InvocationContext, log Logger, suspendHook, resumeHook func() error, direct *directInvocation) (processOutcome StepOutcome, processResult ProcessResult, launched, crashed bool, processErr error) {
	if invocationContext.IsHeadless() {
		return runHeadlessAgentProcess(runner, adapter, options, log)
	}

	// Interactive: release the terminal if a hook is set, then hand it directly to the CLI.
	if suspendHook != nil {
		if err := suspendHook(); err != nil {
			return OutcomeFailed, ProcessResult{}, false, true, err
		}
	}
	directResult, err := interactiveRunnerFn(options.Args, directRunOptions{context: options.Context, workdir: options.Workdir, invocation: direct})
	if resumeHook != nil {
		if resumeErr := resumeHook(); err == nil && resumeErr != nil {
			err = resumeErr
		}
	}
	result := ProcessResult{ExitCode: directResult.ExitCode}
	if directResult.DurabilityFailed {
		if err == nil {
			err = directResult.DurabilityError
		}
		return OutcomeFailed, result, directResult.Started, true, err
	}
	if directResult.Completed {
		if err != nil {
			log.Printf("  warning: interactive turn completed but cleanup failed: %v\n", err)
		}
		return OutcomeSuccess, result, true, false, nil
	}

	if err != nil {
		canceled := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
		return OutcomeFailed, result, directResult.Started, !canceled, err
	}

	// CLI exited without a continue trigger.
	log.Printf("\n  CLI session exited. To resume this workflow, run:\n    agent-runner --resume\n\n")
	return OutcomeAborted, result, true, false, nil
}

func runHeadlessAgentProcess(runner ProcessRunner, adapter cli.Adapter, options *AgentProcessOptions, log Logger) (processOutcome StepOutcome, processResult ProcessResult, launched, crashed bool, processErr error) {
	// Capture stdout so adapters can parse session IDs from process output.
	result, runErr := runner.RunAgent(options)
	// A shutdown signal outranks recovering a completed turn from a wait delay.
	if errors.Is(runErr, stdexec.ErrWaitDelay) && !errors.Is(runErr, ErrRunInterrupted) {
		if detector, ok := adapter.(cli.HeadlessCompletionDetector); ok && detector.HasCompletedHeadlessOutput(result.Stdout) {
			result.ExitCode = 0
			runErr = nil
		}
	}
	if errors.Is(runErr, ErrAgentGroupSurvived) {
		log.Errorf("  %v\n", runErr)
	}
	if errors.Is(runErr, ErrRunInterrupted) {
		return OutcomeAborted, result, result.Started, false, runErr
	}
	if runErr != nil {
		canceled := (errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded)) && !errors.Is(context.Cause(options.Context), cli.ErrCursorResultStall)
		return OutcomeFailed, result, result.Started, !canceled, runErr
	}
	if f, ok := adapter.(cli.HeadlessResultFilter); ok {
		result.ExitCode, result.Stderr = f.FilterHeadlessResult(result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.ExitCode != 0 {
		return OutcomeFailed, result, true, true, nil
	}
	// Only stderr conveys blocked tool calls; stdout can mention the tool in prose.
	for _, line := range strings.Split(strings.ToLower(result.Stderr), "\n") {
		if strings.Contains(line, "askuserquestion") && isToolDisallowedLine(line) {
			log.Errorf("  autonomous session attempted interactive prompt (AskUserQuestion); treating as failure\n")
			return OutcomeFailed, result, true, false, nil
		}
	}
	return OutcomeSuccess, result, true, false, nil
}

// isToolDisallowedLine returns true if a lowercased output line matches a
// pattern indicating the CLI blocked AskUserQuestion (e.g. "not allowed",
// "not available", "disallowed", "not permitted").
func isToolDisallowedLine(line string) bool {
	return strings.Contains(line, "not allowed") ||
		strings.Contains(line, "not available") ||
		strings.Contains(line, "not supported") ||
		strings.Contains(line, "disallowed") ||
		strings.Contains(line, "not permitted")
}

// recordSessionOnSpawn writes session bookkeeping to ctx and flushes state
// before the agent process runs, so a kill mid-step does not orphan the
// session. It is a no-op when sessionID is empty (Codex fresh sessions discover
// the ID post-hoc).
func recordSessionOnSpawn(step *model.Step, ctx *model.ExecutionContext, sessionID string) {
	if sessionID == "" {
		return
	}
	ctx.SessionIDs[step.ID] = sessionID
	if profile := stepProfileName(step, ctx); profile != "" {
		ctx.SessionProfiles[step.ID] = profile
	}
	if model.IsNamedSession(step.Session) {
		ctx.NamedSessions[string(step.Session)] = sessionID
	}
	ctx.LastSessionStepID = step.ID
	if ctx.FlushState != nil {
		ctx.FlushState()
	}
}

func storeDiscoveredSession(
	step *model.Step,
	ctx *model.ExecutionContext,
	discoveredID string,
	log Logger,
) string {
	if discoveredID != "" {
		ctx.SessionIDs[step.ID] = discoveredID
		// stepProfileName reads from the pre-advance LastSessionStepID, so call
		// it before advancing below. Propagates the profile so resume after
		// workflow restart can resolve it for this step.
		if profile := stepProfileName(step, ctx); profile != "" {
			ctx.SessionProfiles[step.ID] = profile
		}
		if model.IsNamedSession(step.Session) {
			ctx.NamedSessions[string(step.Session)] = discoveredID
		}
		ctx.LastSessionStepID = step.ID
		log.Printf("  session: %s\n", discoveredID)
	}
	return discoveredID
}

func emitAgentStart(
	ctx *model.ExecutionContext,
	prefix string,
	startTime time.Time,
	prompt string,
	mode model.StepMode,
	step *model.Step,
	sessionID, cliName, resolvedModel, enrichment string,
) {
	emitStepStart(ctx, prefix, startTime, map[string]any{
		"prompt":              prompt,
		"mode":                string(mode),
		"session_strategy":    string(step.Session),
		"resolved_session_id": sessionID,
		"model":               resolvedModel,
		"cli":                 cliName,
		"enrichment":          enrichment,
	})
}

func emitAgentEnd(
	ctx *model.ExecutionContext,
	prefix string,
	startTime time.Time,
	step *model.Step,
	cliName, sessionID string,
	invocationContext cli.InvocationContext,
	sessionResumed bool,
	agentInvoked bool,
	discoveredID string,
	outcome StepOutcome,
	stdout, stderr string,
	exitCode *int,
	runErr error,
	extraction *cli.UsageExtraction,
	usageErr error,
) {
	resolvedSessionID := discoveredID
	if resolvedSessionID == "" {
		resolvedSessionID = sessionID
	}
	identity := executionIdentity(ctx, step, "step", 0, agentInvoked, cliName, resolvedSessionID)
	identity.SessionResumed = sessionResumed
	data := map[string]any{
		"discovered_session_id":  discoveredID,
		"identity":               identity,
		"usage":                  extraction.Usage,
		"estimated_api_cost_usd": extraction.EstimatedCostUSD,
	}
	if extraction.CostUnavailableReason != "" {
		data["cost_unavailable_reason"] = extraction.CostUnavailableReason
	}
	if extraction.CostReportError != "" {
		data["cost_report_error"] = extraction.CostReportError
	}
	if stdout != "" {
		data["stdout"] = stdout
	}
	if stderr != "" {
		data["stderr"] = stderr
	}
	if exitCode != nil {
		data["exit_code"] = *exitCode
	}
	if runErr != nil {
		data["error"] = runErr.Error()
	}
	if usageErr != nil {
		data["usage_error"] = usageErr.Error()
	}
	emitStepEnd(ctx, prefix, startTime, string(outcome), data, step)
}

//nolint:gocritic // UsageContext is an immutable value shared by adapter capability interfaces.
func extractAgentUsage(adapter cli.Adapter, cliName string, invocationContext cli.InvocationContext, rawStdout string, usageContext cli.UsageContext) (cli.UsageExtraction, error) {
	if !invocationContext.IsHeadless() {
		if invocationContext == cli.ContextAutonomousInteractive {
			if collector, ok := adapter.(cli.InteractiveUsageCollector); ok {
				plan := cli.InteractiveUsagePlan{PrepareErr: model.UnavailableTranscriptSpanUnavailable}
				if usageContext.InteractivePlan != nil {
					plan = *usageContext.InteractivePlan
				}
				return collector.ExtractInteractiveUsage(plan, usageContext), nil
			}
		}
		u := defaultAgentUsage(cliName, false)
		u.Context = &model.ContextMeasurement{Status: model.ContextUnavailable, Reason: u.Reason, Source: "agent-runner"}
		if invocationContext == cli.ContextAutonomousInteractive {
			u.Context.Reason = model.UnavailableContextUnsupported
		}
		return cli.UsageExtraction{Usage: u}, nil
	}
	extractor, ok := adapter.(cli.UsageExtractor)
	if !ok {
		u := defaultAgentUsage(cliName, true)
		u.Context = &model.ContextMeasurement{Status: model.ContextUnavailable, Reason: model.UnavailableContextUnsupported, Source: "agent-runner"}
		return cli.UsageExtraction{Usage: u}, nil
	}
	var extraction cli.UsageExtraction
	var err error
	if contextual, ok := adapter.(cli.ContextualUsageExtractor); ok {
		extraction, err = contextual.ExtractUsageWithContext(rawStdout, usageContext)
	} else {
		extraction, err = extractor.ExtractUsage(rawStdout)
	}
	if err != nil {
		return cli.UsageExtraction{Usage: model.UsageRecord{
			Context: &model.ContextMeasurement{Status: model.ContextUnavailable, Reason: model.UnavailableParseFailure, Source: "agent-runner"},
			Status:  model.UsageUnavailable, Reason: model.UnavailableParseFailure,
			CLI: cliName, Source: "agent-runner",
		}}, fmt.Errorf("%s usage extraction: %w", cliName, err)
	}
	return extraction, nil
}

func defaultAgentUsage(cliName string, headless bool) model.UsageRecord {
	reason := model.UnavailableUnsupportedAdapter
	if !headless {
		reason = model.UnavailableInteractiveContext
	}
	return model.UsageRecord{
		Status: model.UsageUnavailable, Reason: reason, CLI: cliName, Source: "agent-runner",
	}
}

// buildStepPrefix returns a preamble for interactive prompts that orients the
// agent: which step is starting and (for fresh sessions) which workflow it
// belongs to. workflowResumed is true only on the first step after a --resume
// invocation. isSessionReuse is true when the step reuses a CLI session
// (session: resume) — in that case the workflow description is omitted since
// the agent already received it.
func buildStepPrefix(stepID string, ctx *model.ExecutionContext, workflowResumed, isSessionReuse bool) string {
	var sb strings.Builder

	switch {
	case workflowResumed:
		fmt.Fprintf(&sb, "Resuming step: %q. If you already started on this step, resume from where you left off.\n\n", stepID)
	case isSessionReuse:
		fmt.Fprintf(&sb, "Continuing to step %q.\n\n", stepID)
	case ctx.WorkflowName != "":
		fmt.Fprintf(&sb, "You are running in the %q workflow", ctx.WorkflowName)
		if ctx.WorkflowDescription != "" {
			fmt.Fprintf(&sb, ": %s", ctx.WorkflowDescription)
		}
		fmt.Fprintf(&sb, "\n\nThe current step is %q.\n\n", stepID)
	default:
		fmt.Fprintf(&sb, "The current step is %q.\n\n", stepID)
	}

	sb.WriteString("Before doing anything else, announce that you are starting this step.\n\n")
	return sb.String()
}

func buildAgentPrompt(step *model.Step, ctx *model.ExecutionContext, includeIntakeHandoff bool) (prompt, enrichment string, err error) {
	prompt, err = textfmt.InterpolateTyped(step.Prompt, ctx.Params, ctx.CapturedVariables, ctx.BuiltinVarsForStep(step.ID))
	if err != nil {
		return "", "", err
	}

	if eng, ok := ctx.EngineRef.(engine.Engine); ok && eng != nil {
		result := eng.EnrichPrompt(step.ID, ctx.Params, engine.EnrichOptions{
			SessionStrategy: string(step.Session),
		})
		if result != "" {
			enrichment = result
		}
	}
	if includeIntakeHandoff && !strings.Contains(prompt, ctx.IntakeHandoffContents) {
		prompt = "Context from the intake conversation (already provided by the user; do not ask them to repeat it):\n\n" + ctx.IntakeHandoffContents + "\n\n---\n\n" + prompt
	}

	if frame := ctx.RepairFrame; frame != nil && frame.Form == string(model.RepairRerun) && step.ID == frame.Target && ctx.LastFailure != nil {
		evidence := buildRepairEvidenceBlock(ctx.LastFailure.Stdout, ctx.LastFailure.Stderr, guardedResponse(ctx.LastFailure))
		prompt = evidence + "\n\n" + prompt
	}

	return prompt, enrichment, nil
}

func newIntakeHandoffDelivery(ctx *model.ExecutionContext) *intakeHandoffDelivery {
	return &intakeHandoffDelivery{ctx: ctx, claimed: ctx.ClaimIntakeHandoff()}
}

func (d *intakeHandoffDelivery) Started() {
	if d.claimed && d.started.CompareAndSwap(false, true) {
		d.ctx.CompleteIntakeHandoff(true)
		if d.ctx.FlushState != nil {
			d.ctx.FlushState()
		}
	}
}

func (d *intakeHandoffDelivery) Finish() {
	if d.claimed && !d.started.Load() {
		d.ctx.CompleteIntakeHandoff(false)
	}
}

func resolveSessionID(step *model.Step, ctx *model.ExecutionContext) (string, error) {
	if step.Session == model.SessionResume {
		id, err := session.ResolveResumeSession(ctx)
		if err != nil {
			return "", err
		}
		return id, nil
	}
	if step.Session == model.SessionInherit {
		id, err := session.ResolveInheritSession(ctx)
		if err != nil {
			return "", err
		}
		return id, nil
	}
	if model.IsNamedSession(step.Session) {
		// Returns empty string when the session hasn't been created yet (first use).
		return session.ResolveNamedSession(string(step.Session), ctx), nil
	}
	return "", nil
}

// emitAgentFailure records a pre-spawn agent step failure in the audit log and
// surfaces the reason on the step logger — without the latter, the console only
// shows "step failed" while the actual cause is buried in audit.log.
func emitAgentFailure(ctx *model.ExecutionContext, prefix string, startTime time.Time, mode string, step *model.Step, errMsg string, log Logger) {
	if log != nil {
		log.Errorf("agent-runner: step %q: %s\n", step.ID, errMsg)
	}
	emitStepStart(ctx, prefix, startTime, map[string]any{
		"mode":             mode,
		"session_strategy": string(step.Session),
	})
	emitAgentFailureEnd(ctx, prefix, startTime, step, errMsg)
}

// emitAgentPreStartFailure records an invocation-construction failure without
// claiming that the step started. Resolution and adapter construction happen
// before emitAgentStart, so the terminal record is sufficient for diagnostics
// and correctly reports that no agent process was invoked.
func emitAgentPreStartFailure(ctx *model.ExecutionContext, prefix string, startTime time.Time, step *model.Step, errMsg string, log Logger) {
	if log != nil {
		log.Errorf("agent-runner: step %q: %s\n", step.ID, errMsg)
	}
	emitAgentFailureEnd(ctx, prefix, startTime, step, errMsg)
}

func emitAgentFailureEnd(ctx *model.ExecutionContext, prefix string, startTime time.Time, step *model.Step, errMsg string) {
	// A replay absorbs this failure, and the owning check's evidence must survive it.
	if !replayOpen(ctx) {
		RecordPreStartFailure(ctx, step, prefix, errors.New(errMsg))
	}
	cliName := step.CLI
	if cliName == "" {
		cliName = "claude"
	}
	emitStepEnd(ctx, prefix, startTime, "failed", map[string]any{
		"error":                  errMsg,
		"identity":               executionIdentity(ctx, step, "step", 0, false, cliName, ""),
		"usage":                  model.UsageRecord{Status: model.UsageUnavailable, Reason: model.UnavailableNotInvoked, CLI: cliName, Source: "agent-runner"},
		"estimated_api_cost_usd": (*float64)(nil),
	}, step)
}
