package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/config"
	"github.com/codagent/agent-runner/internal/engine"
	"github.com/codagent/agent-runner/internal/loader"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/stateio"
	"github.com/codagent/agent-runner/internal/workflowcatalog"
	builtinworkflows "github.com/codagent/agent-runner/workflows"
)

// ErrAlreadyCompleted is returned by PrepareResume and ResumeWorkflow when
// the recorded state indicates the workflow finished on a previous run.
// Callers use errors.Is to distinguish it from other setup errors.
var ErrAlreadyCompleted = errors.New("workflow already completed")

var ErrSessionNotFound = errors.New("session not found")

var ErrResumeStateChanged = errors.New("run state changed during resume; retry")

// ErrRunClosed is returned by PrepareResume and ResumeWorkflow when the run
// directory carries the closed marker (see runlock.ClosedMarkerName).
var ErrRunClosed = errors.New("run is closed and cannot be resumed")

// refuseClosedRun returns ErrRunClosed, naming the run, when sessionDir has
// been closed.
func refuseClosedRun(sessionDir string) error {
	closed, err := runlock.IsClosed(sessionDir)
	if err != nil {
		return err
	}
	if closed {
		return fmt.Errorf("%w: %s", ErrRunClosed, filepath.Base(sessionDir))
	}
	return nil
}

// RefuseClosedResume returns ErrRunClosed, naming the run, when the run is
// closed and a resume would still execute a step. A closed run that already
// finished stays inspectable, as an open one does: its state or audit log
// says it completed, or its last recorded step completed. A workflow that
// cannot be resolved counts as steps left, so the closed run is refused.
func RefuseClosedResume(stateFilePath string) error {
	closedErr := refuseClosedRun(filepath.Dir(stateFilePath))
	if !errors.Is(closedErr, ErrRunClosed) {
		return closedErr
	}
	state, err := stateio.ReadState(stateFilePath)
	if err == nil && (resumeAlreadyCompleted(stateFilePath, &state) || recordedStepsDone(&state)) {
		return nil
	}
	return closedErr
}

// recordedStepsDone reports whether a resume would find no step left, as
// PrepareResume resolves it.
func recordedStepsDone(state *model.RunState) bool {
	workflow, err := loadRecordedWorkflow(state.WorkflowFile)
	if err != nil {
		return false
	}
	resumeState := restoreResumeContext(state)
	reopenLegacyTerminalRepairFrame(state, resumeState.repairFrame)
	resolved, err := model.ResolveResumeStep(workflow.Steps, resumeState.fromStep, resumeState.completed, resumeState.repairFrame)
	return err == nil && resolved.AllDone
}

// PrepareResume loads the workflow state from stateFilePath, resolves the
// resume step, and calls PrepareRun to initialize the session. Returns a
// RunHandle that callers can pass to ExecuteFromHandle.
func PrepareResume(stateFilePath string, opts *Options) (*RunHandle, error) {
	state, err := stateio.ReadState(stateFilePath)
	if err != nil {
		return nil, err
	}

	if resumeAlreadyCompleted(stateFilePath, &state) {
		return nil, completedResumeError(&state, opts.Until)
	}
	if err := RefuseClosedResume(stateFilePath); err != nil {
		return nil, err
	}
	snapshot, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}

	profileOverride := resumeProfileOverride(opts.ProfileOverride, state.ProfileSet)

	workflow, err := loadRecordedWorkflow(state.WorkflowFile)
	if err != nil {
		return nil, err
	}

	warnIfWorkflowHashChanged(&state, opts.Log)

	resumeState := restoreResumeContext(&state)
	reopenLegacyTerminalRepairFrame(&state, resumeState.repairFrame)

	// Resolve which step to actually resume from — advance past completed steps.
	resolved, err := model.ResolveResumeStep(workflow.Steps, resumeState.fromStep, resumeState.completed, resumeState.repairFrame)
	if err != nil {
		return nil, fmt.Errorf("step no longer exists in workflow: %w", err)
	}
	if resolved.AllDone {
		return nil, completedResumeError(&state, opts.Until)
	}
	if resolved.StepID != resumeState.fromStep {
		// The recorded step finished; its sub-workflow or loop position belongs
		// to that step and must not steer the step resume now starts.
		resumeState.childState = nil
	}
	resumeState.fromStep = resolved.StepID
	if err := validateResumeUntil(&workflow, opts.Until, resolved.StepID); err != nil {
		return nil, err
	}
	var previousStep *model.PreviousStepRecord
	if state.CurrentStep.Nested != nil {
		previousStep = state.CurrentStep.Nested.PreviousStep
	}

	// Create engine if configured
	var eng engine.Engine
	if workflow.Engine != nil {
		engConfig := map[string]any{"type": workflow.Engine.Type}
		maps.Copy(engConfig, workflow.Engine.Extras)
		eng, err = engine.Create(engConfig)
		if err != nil {
			return nil, fmt.Errorf("create engine: %w", err)
		}
	}

	intakeHandoffDelivered := state.IntakeHandoffDelivered
	if !intakeHandoffDelivered && state.IntakeHandoffContents != "" {
		intakeHandoffDelivered = nestedStateHasAgentSession(state.CurrentStep.Nested)
	}
	resumeOpts := &Options{
		From:                   resumeState.fromStep,
		WorkflowFile:           state.WorkflowFile,
		SessionDir:             filepath.Dir(stateFilePath),
		Resume:                 true,
		BeforeResumeLock:       opts.BeforeResumeLock,
		ResumeSnapshot:         snapshot,
		IntakeHandoffContents:  state.IntakeHandoffContents,
		IntakeHandoffDelivered: intakeHandoffDelivered,
		IntakeParentRunID:      state.IntakeParentRunID,
		AgentOverride:          state.AgentOverride,
		ExternalUser:           state.ExternalUser,
		Until:                  opts.Until,
		Engine:                 eng,
		SessionIDs:             resumeState.sessionIDs,
		SessionProfiles:        resumeState.sessionProfiles,
		CapturedVariables:      resumeState.capturedVars,
		LastSessionStepID:      resumeState.lastSessionStepID,
		LastAgent:              resumeState.lastAgent,
		RepairFrame:            resumeState.repairFrame,
		NamedSessions:          resumeState.namedSessions,
		NamedSessionDecls:      resumeState.namedSessionDecls,
		ChildState:             resumeState.childState,
		Crashes:                state.Crashes,
		PreviousStep:           previousStep,
		InteractiveAttempt:     resumeInteractiveAttempt(&state),
		ProcessRunner:          opts.ProcessRunner,
		GlobExpander:           opts.GlobExpander,
		Log:                    opts.Log,
		SuspendHook:            opts.SuspendHook,
		ResumeHook:             opts.ResumeHook,
		PrepareStepHook:        opts.PrepareStepHook,
		UIStepHandler:          opts.UIStepHandler,
		ProfileStore:           opts.ProfileStore,
		ProfileOverride:        profileOverride,
	}

	return PrepareRun(&workflow, state.Params, resumeOpts)
}

func nestedStateHasAgentSession(state *model.NestedStepState) bool {
	if state == nil {
		return false
	}
	if state.LastSessionStepID != "" || len(state.SessionIDs) != 0 || len(state.NamedSessions) != 0 {
		return true
	}
	return nestedStateHasAgentSession(state.Child)
}

func warnIfWorkflowHashChanged(state *model.RunState, log interface{ Printf(string, ...any) }) {
	content, err := loader.ReadWorkflowFile(state.WorkflowFile)
	if err == nil && stateio.ComputeWorkflowHash(string(content)) != state.WorkflowHash && log != nil {
		log.Printf("agent-runner: warning: workflow file has changed since last run\n")
	}
}

func resumeProfileOverride(override config.ProfileOverride, recorded string) config.ProfileOverride {
	if override.Name == "" && recorded != "" {
		return config.ProfileOverride{Name: recorded, Origin: config.OriginState}
	}
	return override
}

type restoredResumeContext struct {
	fromStep          string
	sessionIDs        map[string]string
	sessionProfiles   map[string]string
	capturedVars      map[string]model.CapturedValue
	lastSessionStepID string
	namedSessions     map[string]string
	namedSessionDecls map[string]string
	childState        *model.NestedStepState
	completed         bool
	lastAgent         *model.ExecutionRef
	repairFrame       *model.RepairFrame
}

func restoreResumeContext(state *model.RunState) restoredResumeContext {
	if state.CurrentStep.Nested == nil {
		return restoredResumeContext{fromStep: state.CurrentStep.StepID}
	}
	nested := state.CurrentStep.Nested
	result := restoredResumeContext{
		fromStep:          nested.StepID,
		sessionIDs:        nested.SessionIDs,
		sessionProfiles:   nested.SessionProfiles,
		capturedVars:      nested.CapturedVariables,
		lastSessionStepID: nested.LastSessionStepID,
		namedSessions:     nested.NamedSessions,
		namedSessionDecls: nested.NamedSessionDecls,
		completed:         nested.Completed,
		lastAgent:         nested.LastAgent,
		repairFrame:       nested.Repair,
	}
	if nested.Iteration != nil {
		// Top-level loop step captured mid-iteration. Carry the iteration (and
		// any deeper chain) through as ChildState for ExecuteLoopStep to resume.
		result.childState = &model.NestedStepState{
			StepID: nested.StepID, Iteration: nested.Iteration, LoopVar: nested.LoopVar, Child: nested.Child,
		}
	} else {
		result.childState = nested.Child
	}
	return result
}

// reopenLegacyTerminalRepairFrame converts a replaying rerun frame saved by an
// older runner into the terminal failed phase. Those runners kept failed only in
// memory, so a blocked or exhausted run was saved still replaying with the
// replayed step completed. Resume rewrites state.json without a failure kind,
// so a recorded failure kind means the last invocation finalized as failed
// rather than being interrupted; a hard error leaves the step incomplete and
// keeps resuming that step as before.
func reopenLegacyTerminalRepairFrame(state *model.RunState, frame *model.RepairFrame) {
	nested := state.CurrentStep.Nested
	if frame == nil || nested == nil || !nested.Completed || state.FailureKind == "" {
		return
	}
	if frame.Phase == model.RepairPhaseReplaying && frame.Form == string(model.RepairRerun) {
		frame.Phase = model.RepairPhaseFailed
	}
}

func resumeAlreadyCompleted(stateFilePath string, state *model.RunState) bool {
	if state.Completed {
		return true
	}
	return auditShowsCompleted(filepath.Join(filepath.Dir(stateFilePath), "audit.log"))
}

// auditShowsCompleted treats an unreadable or malformed audit as inconclusive;
// only a successfully parsed run_end can override incomplete persisted state.
func auditShowsCompleted(auditPath string) bool {
	file, err := os.Open(auditPath) // #nosec G304 -- audit path is derived from the selected state file.
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	completed, err := audit.LatestRunCompleted(file)
	return err == nil && completed
}

func loadRecordedWorkflow(workflowFile string) (model.Workflow, error) {
	workflow, err := loader.LoadWorkflow(workflowFile, loader.Options{})
	if err == nil {
		return workflow, nil
	}
	var filenameErr *workflowcatalog.FilenameError
	if builtinworkflows.IsRef(workflowFile) && errors.As(err, &filenameErr) {
		return model.Workflow{}, fmt.Errorf(
			"cannot reload workflow: run predates workflow versioning and cannot be resumed by the current binary; restart the workflow with the current binary or finish this run using the older binary",
		)
	}
	return model.Workflow{}, fmt.Errorf("cannot reload workflow: %w", err)
}

func resumeInteractiveAttempt(state *model.RunState) *model.InteractiveAttemptMetadata {
	if state.CurrentStep.Nested == nil {
		return nil
	}
	return state.CurrentStep.Nested.InteractiveAttempt
}

// ResumeWorkflow resumes a workflow from a state file.
// This is a thin wrapper around PrepareResume + ExecuteFromHandle; existing tests
// and non-TUI callers use this unchanged signature.
func ResumeWorkflow(stateFilePath string, opts *Options) (WorkflowResult, error) {
	h, err := PrepareResume(stateFilePath, opts)
	if err != nil {
		// "already completed" is not an error for the caller
		if errors.Is(err, ErrAlreadyCompleted) {
			if opts.Log != nil {
				opts.Log.Println("agent-runner: workflow already completed")
			}
			return ResultSuccess, nil
		}
		return ResultFailed, err
	}
	return ExecuteFromHandle(h, opts), nil
}

func validateResumeUntil(workflow *model.Workflow, until, from string) error {
	if err := validateUntilStep(workflow, until); err != nil {
		return err
	}
	if until == "" {
		return nil
	}
	fromIndex, untilIndex := -1, -1
	for i := range workflow.Steps {
		if workflow.Steps[i].ID == from {
			fromIndex = i
		}
		if workflow.Steps[i].ID == until {
			untilIndex = i
		}
	}
	if untilIndex < fromIndex {
		return fmt.Errorf("--until step %q is already past the resume point %q", until, from)
	}
	return nil
}

func completedResumeError(state *model.RunState, until string) error {
	if until == "" {
		return ErrAlreadyCompleted
	}
	workflow, err := loadRecordedWorkflow(state.WorkflowFile)
	if err != nil {
		return err
	}
	if err := validateUntilStep(&workflow, until); err != nil {
		return err
	}
	return fmt.Errorf("--until step %q is already past the resume point: workflow completed", until)
}
