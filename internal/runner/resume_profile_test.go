package runner

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/codagent/agent-runner/internal/config"
	"github.com/codagent/agent-runner/internal/exec"
	"github.com/codagent/agent-runner/internal/loader"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/stateio"
	"github.com/google/go-cmp/cmp"
)

const pinnedProfileWorkflow = `name: pinned
steps:
  - id: implement
    agent: implementor
    session: new
    mode: autonomous
    prompt: Implement it.
  - id: gate
    command: false
  - id: polish
    session: resume
    prompt: Polish it.
  - id: review
    agent: implementor
    session: new
    mode: autonomous
    prompt: Review it.
`

func implementorProfiles(cli, modelName string) *config.Config {
	return &config.Config{
		ResolvedProfile: "work",
		ActiveAgents: map[string]*config.Agent{
			"implementor": {DefaultMode: "autonomous", CLI: cli, Model: modelName},
		},
	}
}

// interruptPinnedRun runs the pinned workflow until the gate fails, after the
// implementor session is saved, and returns the session directory.
func interruptPinnedRun(t *testing.T) (sessionDir, workflowPath string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	workflowPath = writeWorkflowFile(t, t.TempDir(), "pinned-v1.0.yaml", pinnedProfileWorkflow)
	workflow, err := loader.LoadWorkflow(workflowPath, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	sessionDir = t.TempDir()
	first := &mockRunner{results: []exec.ProcessResult{{ExitCode: 0}, {ExitCode: 1}}}
	handle, err := PrepareRun(&workflow, nil, &Options{
		WorkflowFile: workflowPath, SessionDir: sessionDir,
		ProfileStore:  implementorProfiles("claude", "sonnet"),
		ProcessRunner: first, GlobExpander: &mockGlob{}, Log: &mockLog{},
	})
	if err != nil {
		t.Fatalf("PrepareRun() error = %v", err)
	}
	if result := ExecuteFromHandle(handle, nil); result != ResultFailed {
		t.Fatalf("initial result = %q, want failure at the gate", result)
	}
	return sessionDir, workflowPath
}

func TestPrepareRunPersistsEffectiveAgentProfiles(t *testing.T) {
	sessionDir, _ := interruptPinnedRun(t)
	state, err := stateio.ReadState(filepath.Join(sessionDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]model.AgentProfilePin{"implementor": {CLI: "claude", Model: "sonnet"}}
	if diff := cmp.Diff(want, state.ProfileAgents); diff != "" {
		t.Fatalf("persisted profile agents mismatch (-want +got):\n%s", diff)
	}
}

func TestResumeUsesPersistedProviderAndModelAfterProfileEdit(t *testing.T) {
	sessionDir, _ := interruptPinnedRun(t)
	sessionID := savedSessionID(t, sessionDir)

	// The profile is edited while the run is interrupted.
	resumed := &mockRunner{}
	handle, err := PrepareResume(filepath.Join(sessionDir, "state.json"), &Options{
		ProfileStore:  implementorProfiles("codex", "gpt-5.2"),
		ProcessRunner: resumed, GlobExpander: &mockGlob{}, Log: &mockLog{},
	})
	if err != nil {
		t.Fatalf("PrepareResume() error = %v", err)
	}
	if result := ExecuteFromHandle(handle, nil); result != ResultSuccess {
		t.Fatalf("resumed result = %q, want success", result)
	}
	agentCalls := agentCallsOf(resumed)
	if len(agentCalls) != 2 {
		t.Fatalf("resumed agent calls = %q, want polish and review", agentCalls)
	}
	polish, review := agentCalls[0], agentCalls[1]
	if polish[0] != "claude" || !containsSeq(polish, "--resume", sessionID) {
		t.Fatalf("polish args = %q, want claude --resume with the saved session", polish)
	}
	if review[0] != "claude" || !containsSeq(review, "--model", "sonnet") {
		t.Fatalf("review args = %q, want claude --model sonnet", review)
	}
}

func TestResumeWithExplicitProfileOverrideUsesUpdatedProfile(t *testing.T) {
	sessionDir, _ := interruptPinnedRun(t)
	resumed := &mockRunner{}
	handle, err := PrepareResume(filepath.Join(sessionDir, "state.json"), &Options{
		ProfileStore:    implementorProfiles("codex", "gpt-5.2"),
		ProfileOverride: config.ProfileOverride{Name: "work", Origin: config.OriginFlag},
		ProcessRunner:   resumed, GlobExpander: &mockGlob{}, Log: &mockLog{},
	})
	if err != nil {
		t.Fatalf("PrepareResume() error = %v", err)
	}
	defer finalizeRun(handle.rs, ResultStopped)
	cfg := handle.rs.ctx.ProfileStore.(*config.Config)
	got, err := cfg.Resolve("implementor")
	if err != nil {
		t.Fatal(err)
	}
	if got.CLI != "codex" || got.Model != "gpt-5.2" {
		t.Fatalf("explicit override resolved %s/%s, want codex/gpt-5.2", got.CLI, got.Model)
	}
}

func TestResumeLegacyStateWithoutPersistedAgentsUsesCurrentProfile(t *testing.T) {
	sessionDir, _ := interruptPinnedRun(t)
	statePath := filepath.Join(sessionDir, "state.json")
	state, err := stateio.ReadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	state.ProfileAgents = nil
	if err := stateio.WriteState(&state, sessionDir); err != nil {
		t.Fatal(err)
	}
	handle, err := PrepareResume(statePath, &Options{
		ProfileStore:  implementorProfiles("codex", "gpt-5.2"),
		ProcessRunner: &mockRunner{}, GlobExpander: &mockGlob{}, Log: &mockLog{},
	})
	if err != nil {
		t.Fatalf("PrepareResume() error = %v", err)
	}
	defer finalizeRun(handle.rs, ResultStopped)
	got, err := handle.rs.ctx.ProfileStore.(*config.Config).Resolve("implementor")
	if err != nil {
		t.Fatal(err)
	}
	if got.CLI != "codex" || got.Model != "gpt-5.2" {
		t.Fatalf("legacy resume resolved %s/%s, want current codex/gpt-5.2", got.CLI, got.Model)
	}
}

func TestResumeFailsWhenRecordedRoleWasRemovedFromProfile(t *testing.T) {
	sessionDir, _ := interruptPinnedRun(t)

	// The implementor role is removed while the run is interrupted. The
	// recorded provider and model are not enough to run the role, so resume
	// fails before launching an agent instead of guessing the other fields.
	resumed := &mockRunner{}
	log := &mockLog{}
	handle, err := PrepareResume(filepath.Join(sessionDir, "state.json"), &Options{
		ProfileStore: &config.Config{
			ResolvedProfile: "work",
			ActiveAgents: map[string]*config.Agent{
				"reviewer": {DefaultMode: "autonomous", CLI: "codex"},
			},
		},
		ProcessRunner: resumed, GlobExpander: &mockGlob{}, Log: log,
	})
	if err != nil {
		t.Fatalf("PrepareResume() error = %v", err)
	}
	if result := ExecuteFromHandle(handle, nil); result != ResultFailed {
		t.Fatalf("resumed result = %q, want failure", result)
	}
	if calls := agentCallsOf(resumed); len(calls) != 0 {
		t.Fatalf("resumed agent calls = %q, want none", calls)
	}
	want := `agent "implementor" not found in active profile`
	if !slices.ContainsFunc(log.lines, func(line string) bool { return strings.Contains(line, want) }) {
		t.Fatalf("log lines = %q, want an error containing %q", log.lines, want)
	}
}

func TestFailedResumeKeepsPinForRoleRemovedFromProfile(t *testing.T) {
	sessionDir, _ := interruptPinnedRun(t)
	statePath := filepath.Join(sessionDir, "state.json")
	sessionID := savedSessionID(t, sessionDir)

	// The implementor role is removed, so this resume fails and rewrites state.
	handle, err := PrepareResume(statePath, &Options{
		ProfileStore: &config.Config{
			ResolvedProfile: "work",
			ActiveAgents: map[string]*config.Agent{
				"reviewer": {DefaultMode: "autonomous", CLI: "codex"},
			},
		},
		ProcessRunner: &mockRunner{}, GlobExpander: &mockGlob{}, Log: &mockLog{},
	})
	if err != nil {
		t.Fatalf("first PrepareResume() error = %v", err)
	}
	if result := ExecuteFromHandle(handle, nil); result != ResultFailed {
		t.Fatalf("first resumed result = %q, want failure", result)
	}

	// The role is restored with a different provider. The saved session must
	// still resume with the provider that created it.
	resumed := &mockRunner{}
	handle, err = PrepareResume(statePath, &Options{
		ProfileStore:  implementorProfiles("codex", "gpt-5.2"),
		ProcessRunner: resumed, GlobExpander: &mockGlob{}, Log: &mockLog{},
	})
	if err != nil {
		t.Fatalf("second PrepareResume() error = %v", err)
	}
	if result := ExecuteFromHandle(handle, nil); result != ResultSuccess {
		t.Fatalf("second resumed result = %q, want success", result)
	}
	calls := agentCallsOf(resumed)
	if len(calls) == 0 {
		t.Fatal("second resume launched no agent")
	}
	if polish := calls[0]; polish[0] != "claude" || !containsSeq(polish, "--resume", sessionID) {
		t.Fatalf("polish args = %q, want claude --resume with the saved session", polish)
	}
}

func TestNewRunUsesUpdatedProfile(t *testing.T) {
	interruptPinnedRun(t)
	workflowPath := writeWorkflowFile(t, t.TempDir(), "pinned-v1.0.yaml", pinnedProfileWorkflow)
	workflow, err := loader.LoadWorkflow(workflowPath, loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fresh := &mockRunner{results: []exec.ProcessResult{{ExitCode: 0}, {ExitCode: 1}}}
	handle, err := PrepareRun(&workflow, nil, &Options{
		WorkflowFile: workflowPath, SessionDir: t.TempDir(),
		ProfileStore:  implementorProfiles("codex", "gpt-5.2"),
		ProcessRunner: fresh, GlobExpander: &mockGlob{}, Log: &mockLog{},
	})
	if err != nil {
		t.Fatalf("PrepareRun() error = %v", err)
	}
	ExecuteFromHandle(handle, nil)
	if args := lastAgentCall(t, fresh); args[0] != "codex" {
		t.Fatalf("new run agent args = %q, want codex", args)
	}
}

func agentCallsOf(r *mockRunner) [][]string {
	var calls [][]string
	for _, call := range r.calls {
		if len(call) > 0 && call[0] != "sh" {
			calls = append(calls, call)
		}
	}
	return calls
}

func containsSeq(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

// savedSessionID returns the session ID the interrupted run saved for the
// implement step.
func savedSessionID(t *testing.T, sessionDir string) string {
	t.Helper()
	state, err := stateio.ReadState(filepath.Join(sessionDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if state.CurrentStep.Nested == nil || state.CurrentStep.Nested.SessionIDs["implement"] == "" {
		t.Fatalf("state has no saved implement session: %#v", state.CurrentStep)
	}
	return state.CurrentStep.Nested.SessionIDs["implement"]
}

func lastAgentCall(t *testing.T, r *mockRunner) []string {
	t.Helper()
	for i := len(r.calls) - 1; i >= 0; i-- {
		if len(r.calls[i]) > 0 && r.calls[i][0] != "sh" {
			return r.calls[i]
		}
	}
	t.Fatalf("no agent call recorded: %q", r.calls)
	return nil
}
