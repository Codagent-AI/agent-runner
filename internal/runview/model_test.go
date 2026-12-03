package runview

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/google/go-cmp/cmp"

	"github.com/codagent/agent-runner/internal/liverun"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/tuistyle"
)

func newTestModel(tree *Tree, entered Entered) *Model {
	return &Model{
		tree:       tree,
		entered:    entered,
		path:       []*StepNode{tree.Root},
		loadedFull: make(map[string]bool),
		termWidth:  120,
		termHeight: 40,
		altScreen:  entered != FromLiveRun,
	}
}

func simpleTree() *Tree {
	root := &StepNode{
		ID:     "test-workflow",
		Type:   NodeRoot,
		Status: StatusInProgress,
	}
	shell := &StepNode{
		ID:            "build",
		Type:          NodeShell,
		Status:        StatusSuccess,
		Parent:        root,
		StaticCommand: "go build ./...",
		ExitCode:      intPtr(0),
	}
	agent := &StepNode{
		ID:          "implement",
		Type:        NodeInteractiveAgent,
		Status:      StatusInProgress,
		Parent:      root,
		StaticAgent: "implementor",
		AgentCLI:    "claude",
		SessionID:   "session-abc-123",
	}
	loop := &StepNode{
		ID:                  "tasks",
		Type:                NodeLoop,
		Status:              StatusInProgress,
		Parent:              root,
		StaticLoopOver:      "tasks/*.md",
		StaticLoopAs:        "task_file",
		IterationsCompleted: 2,
		LoopMatches:         []string{"tasks/a.md", "tasks/b.md", "tasks/c.md"},
	}
	iter1 := &StepNode{
		ID:             "tasks",
		Type:           NodeIteration,
		Status:         StatusSuccess,
		Parent:         loop,
		IterationIndex: 0,
		BindingValue:   "tasks/a.md",
	}
	iter1child := &StepNode{
		ID:     "run-task",
		Type:   NodeShell,
		Status: StatusSuccess,
		Parent: iter1,
	}
	iter1.Children = []*StepNode{iter1child}
	iter2 := &StepNode{
		ID:             "tasks",
		Type:           NodeIteration,
		Status:         StatusInProgress,
		Parent:         loop,
		IterationIndex: 1,
		BindingValue:   "tasks/b.md",
	}
	loop.Children = []*StepNode{iter1, iter2}
	subwf := &StepNode{
		ID:             "verify",
		Type:           NodeSubWorkflow,
		Status:         StatusPending,
		Parent:         root,
		StaticWorkflow: "verify-task.yaml",
	}
	root.Children = []*StepNode{shell, agent, loop, subwf}
	return &Tree{Root: root}
}

func intPtr(v int) *int { return &v }

func TestModel_Navigation_UpDown(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)

	if m.cursor != 0 {
		t.Fatalf("initial cursor = %d, want 0", m.cursor)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("after down: cursor = %d, want 1", m.cursor)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if m.cursor != 0 {
		t.Fatalf("after up: cursor = %d, want 0", m.cursor)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if m.cursor != 0 {
		t.Fatalf("after up at 0: cursor = %d, want 0", m.cursor)
	}
}

func TestResumeAgentTargetUsesNearestSelectedWorkflowAncestor(t *testing.T) {
	root := &StepNode{ID: "root", Type: NodeRoot, Status: StatusSuccess}
	rootAgent := &StepNode{ID: "root-agent", Type: NodeHeadlessAgent, Status: StatusSuccess, Parent: root, SessionID: "root-session"}
	nested := &StepNode{ID: "nested", Type: NodeSubWorkflow, Status: StatusSuccess, Parent: root}
	nestedAgent := &StepNode{ID: "nested-agent", Type: NodeHeadlessAgent, Status: StatusSuccess, Parent: nested, SessionID: "nested-session"}
	selectedShell := &StepNode{ID: "selected-shell", Type: NodeShell, Status: StatusSuccess, Parent: nested}
	directCall := &StepNode{ID: "direct", Type: NodeAgentCall, Status: StatusSuccess, Parent: root, SessionID: "call-session"}
	nested.Children = []*StepNode{nestedAgent, selectedShell}
	root.Children = []*StepNode{rootAgent, nested, directCall}

	m := newTestModel(&Tree{Root: root}, FromInspect)
	// The user has not drilled into nested; selection arrived through inline
	// expansion, so manual scope remains root.
	m.setSelected(selectedShell)
	if got := m.resumeAgentTargetForSelection(); got != nestedAgent {
		t.Fatalf("inline nested fallback = %v, want nested workflow agent", got)
	}
	m.setSelected(directCall)
	if got := m.resumeAgentTargetForSelection(); got != directCall {
		t.Fatalf("direct selected resume = %v, want selected call", got)
	}
}

func TestNewHistoricalFailedRunSelectsFailedLeafAtRootScope(t *testing.T) {
	base := t.TempDir()
	workflowPath := filepath.Join(base, "workflows", "root.yaml")
	writeFile(t, workflowPath, "name: root\nsteps:\n  - id: passes\n    command: true\n  - id: fails\n    command: false\n")
	projectDir := filepath.Join(base, "project")
	sessionDir := filepath.Join(projectDir, "runs", "root-2026-08-03T00-00-00-000000000Z")
	state, err := json.Marshal(model.RunState{WorkflowFile: workflowPath, WorkflowName: "root", Completed: true})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(sessionDir, "state.json"), string(state))
	writeFile(t, filepath.Join(sessionDir, "audit.log"), "2026-08-03T00:00:00Z run_start {}\n"+
		"2026-08-03T00:00:01Z [passes] step_start {\"command\":\"true\"}\n"+
		"2026-08-03T00:00:02Z [passes] step_end {\"outcome\":\"success\"}\n"+
		"2026-08-03T00:00:03Z [fails] step_start {\"command\":\"false\"}\n"+
		"2026-08-03T00:00:04Z [fails] step_end {\"outcome\":\"failed\",\"exit_code\":1}\n"+
		"2026-08-03T00:00:05Z run_end {\"outcome\":\"failed\"}\n")

	m, err := New(sessionDir, projectDir, FromInspect)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.selectedNode(); got == nil || got.ID != "fails" {
		t.Fatalf("historical failed selection = %v, want failed leaf", got)
	}
	if len(m.path) != 1 || m.path[0] != m.tree.Root {
		t.Fatalf("historical failed path = %#v, want root scope", m.path)
	}
	if m.showSummary {
		t.Fatal("failed historical run opened summary instead of detail")
	}
}

func TestNewHistoricalFailedNestedRunSelectsFailedLeafAfterLoadingSavedScope(t *testing.T) {
	base := t.TempDir()
	workflowDir := filepath.Join(base, "workflows")
	workflowPath := filepath.Join(workflowDir, "root-v1.0.yaml")
	childWorkflowPath := filepath.Join(workflowDir, "child-v1.0.yaml")
	writeFile(t, workflowPath, "name: root\nsteps:\n  - id: earlier\n    command: true\n  - id: nested\n    workflow: child-v1.0.yaml\n")
	writeFile(t, childWorkflowPath, "name: child\nsteps:\n  - id: failing-leaf\n    command: false\n")
	projectDir := filepath.Join(base, "project")
	sessionDir := filepath.Join(projectDir, "runs", "root-2026-08-03T00-00-00-000000000Z")
	state, err := json.Marshal(model.RunState{
		WorkflowFile: workflowPath,
		WorkflowName: "root",
		CurrentStep: model.CurrentStep{Nested: &model.NestedStepState{
			StepID: "nested",
			Child:  &model.NestedStepState{StepID: "failing-leaf"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(sessionDir, "state.json"), string(state))
	writeFile(t, filepath.Join(sessionDir, "audit.log"), "2026-08-03T00:00:00Z run_start {}\n"+
		"2026-08-03T00:00:01Z [earlier] step_start {\"command\":\"true\"}\n"+
		"2026-08-03T00:00:02Z [earlier] step_end {\"outcome\":\"success\"}\n"+
		"2026-08-03T00:00:03Z [nested] step_start {\"workflow_path\":\""+childWorkflowPath+"\"}\n"+
		"2026-08-03T00:00:04Z [nested, sub:child] sub_workflow_start {\"workflow_name\":\"child\",\"workflow_path\":\""+childWorkflowPath+"\"}\n"+
		"2026-08-03T00:00:05Z [nested, sub:child, failing-leaf] step_start {\"command\":\"false\"}\n"+
		"2026-08-03T00:00:06Z [nested, sub:child, failing-leaf] step_end {\"outcome\":\"failed\",\"exit_code\":7}\n"+
		"2026-08-03T00:00:07Z [nested, sub:child] sub_workflow_end {\"outcome\":\"failed\"}\n"+
		"2026-08-03T00:00:08Z [nested] step_end {\"outcome\":\"failed\"}\n"+
		"2026-08-03T00:00:09Z run_end {\"outcome\":\"failed\"}\n")

	m, err := New(sessionDir, projectDir, FromInspect)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.selectedNode(); got == nil || got.ID != "failing-leaf" {
		nested := childByID(m.tree.Root, "nested")
		t.Fatalf("historical nested failed selection = %v, want failing-leaf (root=%v nested=%v loaded=%v children=%v failed=%v)", got, m.tree.Root.Status, nested.Status, nested.SubLoaded, nested.Children, findFailedLeaf(m.tree.Root))
	}
	if len(m.path) != 1 || m.path[0] != m.tree.Root {
		t.Fatalf("historical nested failed path = %#v, want root scope", m.path)
	}
}

func TestModel_Navigation_UpDownDoesNotClearScreen(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if cmd != nil {
		t.Fatal("down navigation should redraw through Bubble Tea diffing without requesting a screen clear")
	}

	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if cmd != nil {
		t.Fatal("up navigation should redraw through Bubble Tea diffing without requesting a screen clear")
	}
}

func TestModel_Init_InactiveRunDoesNotSchedulePollingOrPulse(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.active = false
	m.running = false

	if cmd := m.Init(); cmd != nil {
		t.Fatal("inactive run view should not schedule refresh or pulse timers")
	}
}

func TestModel_Update_InactiveRefreshDoesNotReschedule(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.active = false
	m.running = false

	_, cmd := m.Update(tuistyle.RefreshMsg{})
	if cmd != nil {
		t.Fatal("inactive run view should ignore stale refresh messages without rescheduling")
	}
}

func TestModel_Update_InactivePulseDoesNotRescheduleOrAdvance(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.active = false
	m.running = false
	m.pulsePhase = 1.25

	_, cmd := m.Update(tuistyle.PulseMsg{})
	if cmd != nil {
		t.Fatal("inactive run view should ignore stale pulse messages without rescheduling")
	}
	if m.pulsePhase != 1.25 {
		t.Fatalf("pulsePhase = %v, want 1.25", m.pulsePhase)
	}
}

func TestModel_Navigation_SelectsInlineExpansionRows(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	setup := &StepNode{ID: "setup", Type: NodeShell, Status: StatusSuccess, Parent: root}
	review := &StepNode{ID: "review", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: root}
	cleanup := &StepNode{ID: "cleanup", Type: NodeShell, Status: StatusPending, Parent: root}
	root.Children = []*StepNode{setup, review, cleanup}

	verify := &StepNode{ID: "verify", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: review}
	review.Children = []*StepNode{verify}
	summarize := &StepNode{ID: "summarize", Type: NodeHeadlessAgent, Status: StatusInProgress, Parent: verify}
	verify.Children = []*StepNode{summarize}

	m := newTestModel(&Tree{Root: root}, FromList)
	m.cursor = 1

	rows := m.buildStepRows(root.Children)
	if len(rows) <= len(root.Children) {
		t.Fatalf("expected expansion rows to be present, got %d rows for %d children", len(rows), len(root.Children))
	}

	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if got := m.selectedNode(); got != verify {
		t.Fatalf("after down: selected node = %v, want inline verify", got)
	}

	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if got := m.selectedNode(); got != review {
		t.Fatalf("after up: selected node = %v, want review", got)
	}
}

// j and k scroll the selected detail offset without moving tree selection.
func TestModel_JK_ScrollsLogPane(t *testing.T) {
	m := newLiveModelWithFlags()
	m.cursor = 1
	selected := m.selectedNode()
	initial := m.detailOffset

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	if m.detailOffset <= initial {
		t.Fatal("j should increase detailOffset")
	}
	if !m.followActive {
		t.Error("j should preserve active follow")
	}

	scrolled := m.detailOffset
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})
	if m.detailOffset >= scrolled {
		t.Fatal("k should decrease detailOffset")
	}
	if m.followTail {
		t.Error("k should clear tail follow")
	}
	if m.selectedNode() != selected {
		t.Fatalf("detail scrolling changed selected node from %v to %v", selected, m.selectedNode())
	}
}

// PgUp and PgDown are not bound; they must be no-ops.
func TestModel_PgUpPgDown_NoOp(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.detailOffset = 0

	m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	if m.detailOffset != 0 {
		t.Fatal("PgDown should not change detailOffset (unbound)")
	}

	m.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	if m.detailOffset != 0 {
		t.Fatal("PgUp should not change detailOffset (unbound)")
	}
}

func TestModel_EndKey_NoOp(t *testing.T) {
	m := newLiveModelWithFlags()

	initial := m.detailOffset
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	if m.detailOffset != initial {
		t.Error("End key should be a no-op")
	}
}

func TestModel_GKey_NoOp(t *testing.T) {
	m := newLiveModelWithFlags()
	initial := m.detailOffset

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("G")})
	if m.detailOffset != initial {
		t.Error("G key should be a no-op (not bound)")
	}
}

func TestModel_C_CopiesSelectedStepDetail(t *testing.T) {
	tree := simpleTree()
	tree.Root.Children[0].Stdout = "build ok\nnext line"
	m := newTestModel(tree, FromList)
	m.cursor = 0
	m.originCwd = "/repo/project"

	var copied string
	oldWrite := writeClipboard
	writeClipboard = func(text string) error {
		copied = text
		return nil
	}
	defer func() { writeClipboard = oldWrite }()

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("c")})
	if cmd == nil {
		t.Fatal("copy should schedule success notice clearing")
	}

	if copied == "" {
		t.Fatal("expected selected step detail to be copied")
	}
	for _, want := range []string{"directory: /repo/project", "breadcrumb:", "test-workflow", "build", "Current command", "go build ./...", "Current output", "stdout:", "build ok", "next line"} {
		if !strings.Contains(copied, want) {
			t.Fatalf("copied detail missing %q:\n%s", want, copied)
		}
	}
	if strings.Contains(copied, "\x1b[") {
		t.Fatalf("copied detail should be plain text, got ANSI escape in %q", copied)
	}
	if m.notice != "copied selected step detail" {
		t.Fatalf("notice = %q, want copy success notice", m.notice)
	}
	if help := m.renderHelpBar(); !strings.Contains(help, "c copy") {
		t.Fatalf("help bar should advertise copy key, got %q", help)
	}
}

func TestModel_CopyNoticeExpiresOnlyWhenStillCurrent(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.notice = "copied selected step detail"
	m.copyNoticeSeq = 2

	m.Update(copyNoticeExpiredMsg{seq: 1})
	if m.notice != "copied selected step detail" {
		t.Fatalf("notice = %q, want stale copy success notice preserved", m.notice)
	}

	m.Update(copyNoticeExpiredMsg{seq: 2})
	if m.notice != "" {
		t.Fatalf("notice = %q, want cleared copy success notice", m.notice)
	}

	m.notice = "copy failed: clipboard unavailable"
	m.Update(copyNoticeExpiredMsg{seq: 2})
	if m.notice != "copy failed: clipboard unavailable" {
		t.Fatalf("notice = %q, want unrelated notice preserved", m.notice)
	}
}

func TestModel_C_ShowsNoticeWhenClipboardWriteFails(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)

	oldWrite := writeClipboard
	writeClipboard = func(string) error {
		return errors.New("clipboard unavailable")
	}
	defer func() { writeClipboard = oldWrite }()

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("c")})
	if cmd != nil {
		t.Fatalf("failed copy should not schedule success notice clearing, got %v", cmd)
	}

	if !strings.Contains(m.notice, "copy failed: clipboard unavailable") {
		t.Fatalf("notice = %q, want clipboard failure notice", m.notice)
	}
}

// r on an inactive run emits ResumeRunMsg.
func TestModel_R_InactiveRun_EmitsResumeRunMsg(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusInProgress
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd == nil {
		t.Fatal("r on inactive run should produce a cmd")
	}
	msg := cmd()
	rr, ok := msg.(ResumeRunMsg)
	if !ok {
		t.Fatalf("expected ResumeRunMsg, got %T", msg)
	}
	if rr.RunID != "my-run-id" {
		t.Fatalf("RunID = %q, want %q", rr.RunID, "my-run-id")
	}
}

// r works at any drill depth.
func TestModel_R_WorksAtAnyDrillDepth(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusInProgress
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"

	// Drill into loop (index 2).
	m.cursor = 2
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.path) != 2 {
		t.Fatalf("expected drilled path len 2, got %d", len(m.path))
	}

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd == nil {
		t.Fatal("r at drill depth should produce a cmd")
	}
	msg := cmd()
	if _, ok := msg.(ResumeRunMsg); !ok {
		t.Fatalf("expected ResumeRunMsg at drill depth, got %T", msg)
	}
}

// r is ignored while a workflow is running live.
func TestModel_R_IgnoredWhileRunning(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true
	m.sessionDir = "/runs/my-run-id"

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd != nil {
		t.Fatalf("r while running should be no-op, got cmd %v", cmd)
	}
}

// r is ignored on an active run (lock held by another process).
func TestModel_R_IgnoredOnActiveRun(t *testing.T) {
	tree := simpleTree()
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"
	m.active = true

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd != nil {
		t.Fatalf("r on active run should be no-op, got cmd %v", cmd)
	}
}

func TestModel_D_InactiveRun_EmitsLaunchDebugMsg(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusFailed
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"
	m.projectDir = "/home/me/.agent-runner/projects/-workspace-project"
	m.originCwd = "/workspace/project"

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	if cmd == nil {
		t.Fatal("d on inactive run should produce a cmd")
	}
	msg := cmd()
	want := LaunchDebugMsg{
		FailedRunID:      "my-run-id",
		FailedSessionDir: "/runs/my-run-id",
		FailedProjectDir: "/workspace/project",
	}
	got, ok := msg.(LaunchDebugMsg)
	if !ok {
		t.Fatalf("expected LaunchDebugMsg, got %T", msg)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("LaunchDebugMsg mismatch (-want +got):\n%s", diff)
	}
}

func TestModel_D_WorksAtAnyDrillDepth(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusSuccess
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"
	m.projectDir = "/home/me/.agent-runner/projects/-workspace-project"
	m.originCwd = "/workspace/project"

	m.cursor = 2
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.path) != 2 {
		t.Fatalf("expected drilled path len 2, got %d", len(m.path))
	}

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	if cmd == nil {
		t.Fatal("d at drill depth should produce a cmd")
	}
	msg := cmd()
	want := LaunchDebugMsg{
		FailedRunID:      "my-run-id",
		FailedSessionDir: "/runs/my-run-id",
		FailedProjectDir: "/workspace/project",
	}
	got, ok := msg.(LaunchDebugMsg)
	if !ok {
		t.Fatalf("expected LaunchDebugMsg, got %T", msg)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("LaunchDebugMsg mismatch (-want +got):\n%s", diff)
	}
}

func TestModel_D_InTopLevelLiveRun_StoresDebugTargetAndQuits(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusFailed
	m := newTestModel(tree, FromLiveRun)
	m.sessionDir = "/runs/my-run-id"
	m.projectDir = "/home/me/.agent-runner/projects/-workspace-project"
	m.originCwd = "/workspace/project"
	m.running = false
	m.liveResult = "failed"

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	if cmd == nil {
		t.Fatal("d on failed live run should produce a launch command")
	}
	msg := cmd()
	next, quit := m.Update(msg)
	m = next.(*Model)
	if _, ok := quit().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg, got %T", quit())
	}
	if m.LaunchDebugRunID() != "my-run-id" {
		t.Fatalf("LaunchDebugRunID = %q, want my-run-id", m.LaunchDebugRunID())
	}
	if m.LaunchDebugSessionDir() != "/runs/my-run-id" {
		t.Fatalf("LaunchDebugSessionDir = %q, want /runs/my-run-id", m.LaunchDebugSessionDir())
	}
	if m.LaunchDebugProjectDir() != "/workspace/project" {
		t.Fatalf("LaunchDebugProjectDir = %q, want /workspace/project", m.LaunchDebugProjectDir())
	}
}

func TestModel_D_IgnoredWhileRunning(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true
	m.sessionDir = "/runs/my-run-id"

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	if cmd != nil {
		t.Fatalf("d while running should be no-op, got cmd %v", cmd)
	}
}

func TestModel_D_IgnoredOnActiveRun(t *testing.T) {
	tree := simpleTree()
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"
	m.active = true

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("d")})
	if cmd != nil {
		t.Fatalf("d on active run should be no-op, got cmd %v", cmd)
	}
}

func TestModel_R_CompletedRun_SelectedAgent_EmitsResumeMsg(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusSuccess
	tree.Root.Children[1].Status = StatusSuccess
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"
	m.cursor = 1

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd == nil {
		t.Fatal("r on selected agent in completed run should produce a cmd")
	}
	msg := cmd()
	resume, ok := msg.(ResumeMsg)
	if !ok {
		t.Fatalf("expected ResumeMsg, got %T", msg)
	}
	if resume.SessionID != "session-abc-123" {
		t.Fatalf("SessionID = %q, want session-abc-123", resume.SessionID)
	}
}

func TestModel_R_CompletedRun_NonAgent_ResumesLastAgentInCurrentWorkflow(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	firstAgent := &StepNode{
		ID:        "proposal",
		Type:      NodeInteractiveAgent,
		Status:    StatusSuccess,
		Parent:    root,
		AgentCLI:  "claude",
		SessionID: "session-first",
	}
	shell := &StepNode{ID: "archive", Type: NodeShell, Status: StatusSuccess, Parent: root}
	lastAgent := &StepNode{
		ID:        "design",
		Type:      NodeInteractiveAgent,
		Status:    StatusSuccess,
		Parent:    root,
		AgentCLI:  "codex",
		SessionID: "session-last",
	}
	root.Children = []*StepNode{firstAgent, shell, lastAgent}

	m := newTestModel(&Tree{Root: root}, FromList)
	m.cursor = 1

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd == nil {
		t.Fatal("r on non-agent in completed run should produce a cmd")
	}
	msg := cmd()
	resume, ok := msg.(ResumeMsg)
	if !ok {
		t.Fatalf("expected ResumeMsg, got %T", msg)
	}
	if resume.SessionID != "session-last" {
		t.Fatalf("SessionID = %q, want session-last", resume.SessionID)
	}
	if resume.AgentCLI != "codex" {
		t.Fatalf("AgentCLI = %q, want codex", resume.AgentCLI)
	}
}

func TestModel_R_CompletedRun_NonAgent_ResumesLastAgentInsideSubWorkflow(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	rootAgent := &StepNode{
		ID:        "proposal",
		Type:      NodeInteractiveAgent,
		Status:    StatusSuccess,
		Parent:    root,
		AgentCLI:  "claude",
		SessionID: "session-root",
	}
	subwf := &StepNode{ID: "review-flow", Type: NodeSubWorkflow, Status: StatusSuccess, Parent: root, SubLoaded: true}
	nestedAgent := &StepNode{
		ID:        "review",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "codex",
		SessionID: "session-subworkflow",
	}
	subwf.Children = []*StepNode{nestedAgent}
	shell := &StepNode{ID: "archive", Type: NodeShell, Status: StatusSuccess, Parent: root}
	root.Children = []*StepNode{rootAgent, subwf, shell}

	m := newTestModel(&Tree{Root: root}, FromList)
	m.cursor = 2

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd == nil {
		t.Fatal("r on non-agent in completed run should produce a cmd")
	}
	msg := cmd()
	resume, ok := msg.(ResumeMsg)
	if !ok {
		t.Fatalf("expected ResumeMsg, got %T", msg)
	}
	if resume.SessionID != "session-subworkflow" {
		t.Fatalf("SessionID = %q, want session-subworkflow", resume.SessionID)
	}
	if resume.AgentCLI != "codex" {
		t.Fatalf("AgentCLI = %q, want codex", resume.AgentCLI)
	}
}

func TestModel_R_CompletedRun_SelectedSubWorkflow_ResumesLastAgentInSelectedWorkflow(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	rootAgent := &StepNode{
		ID:        "root-agent",
		Type:      NodeInteractiveAgent,
		Status:    StatusSuccess,
		Parent:    root,
		AgentCLI:  "claude",
		SessionID: "session-root",
	}
	subwf := &StepNode{
		ID:        "review-flow",
		Type:      NodeSubWorkflow,
		Status:    StatusSuccess,
		Parent:    root,
		SubLoaded: true,
	}
	nestedShell := &StepNode{ID: "precheck", Type: NodeShell, Status: StatusSuccess, Parent: subwf}
	nestedAgent := &StepNode{
		ID:        "review",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "codex",
		SessionID: "session-nested",
	}
	subwf.Children = []*StepNode{nestedShell, nestedAgent}
	root.Children = []*StepNode{rootAgent, subwf}

	m := newTestModel(&Tree{Root: root}, FromList)
	m.cursor = 1

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd == nil {
		t.Fatal("r on selected sub-workflow in completed run should produce a cmd")
	}
	msg := cmd()
	resume, ok := msg.(ResumeMsg)
	if !ok {
		t.Fatalf("expected ResumeMsg, got %T", msg)
	}
	if resume.SessionID != "session-nested" {
		t.Fatalf("SessionID = %q, want session-nested", resume.SessionID)
	}
}

func TestModel_R_CompletedRun_NoAgentSession_NoOp(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	root.Children = []*StepNode{{ID: "archive", Type: NodeShell, Status: StatusSuccess, Parent: root}}
	m := newTestModel(&Tree{Root: root}, FromList)

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd != nil {
		t.Fatalf("r on completed run with no agent session should be no-op, got cmd %v", cmd)
	}
}

// r resumes a failed workflow run even when no individual agent session is resumable.
func TestModel_R_FailedRun_EmitsResumeRunMsg(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusFailed}
	root.Children = []*StepNode{{ID: "archive", Type: NodeShell, Status: StatusFailed, Parent: root}}
	tree := &Tree{Root: root}
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd == nil {
		t.Fatal("r on failed run should produce a cmd")
	}
	msg := cmd()
	resume, ok := msg.(ResumeRunMsg)
	if !ok {
		t.Fatalf("expected ResumeRunMsg, got %T", msg)
	}
	if resume.RunID != "my-run-id" {
		t.Fatalf("RunID = %q, want %q", resume.RunID, "my-run-id")
	}
}

// r is ignored when liveResult is set (just-finished live run, not inactive).
func TestModel_R_IgnoredAfterLiveRunFinishes(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = false
	m.liveResult = "success"
	m.sessionDir = "/runs/my-run-id"

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if cmd != nil {
		t.Fatalf("r after live run completes should be no-op, got cmd %v", cmd)
	}
}

func TestModel_Breadcrumb_ShowsAffordance_WhenInactive(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusInProgress
	m := newTestModel(tree, FromList)

	bc := m.renderBreadcrumb()
	if !containsString(bc, "r to resume") {
		t.Errorf("breadcrumb should show '(r to resume)' for inactive run: %q", bc)
	}
}

func TestModel_Breadcrumb_ShowsRecordedNonDefaultProfileDuringLiveRun(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)
	m.profileSet = "copilot"
	if got := stripANSI(m.renderBreadcrumb()); !strings.Contains(got, "profile: copilot") {
		t.Fatalf("breadcrumb = %q, want recorded profile", got)
	}
}

func TestModel_Breadcrumb_HidesDefaultProfile(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)
	m.profileSet = "default"
	if got := stripANSI(m.renderBreadcrumb()); strings.Contains(got, "profile:") {
		t.Fatalf("breadcrumb = %q, want no default profile segment", got)
	}
}

func TestModel_Breadcrumb_ShowsRecordedPullRequestLink(t *testing.T) {
	m := newTestModel(simpleTree(), FromInspect)
	url := "https://github.com/Codagent-AI/agent-runner/pull/62"
	m.tree.ApplyEvent(RawEvent{Type: "pull_request_recorded", Data: map[string]any{"url": url}})

	breadcrumb := m.renderBreadcrumb()
	if got := tuistyle.Sanitize(breadcrumb); !strings.Contains(got, "PR #62") {
		t.Fatalf("breadcrumb = %q, want PR label", got)
	}
	wantLink := "\x1b]8;;" + url + "\x1b\\PR #62\x1b]8;;\x1b\\"
	if !strings.Contains(breadcrumb, wantLink) {
		t.Fatalf("breadcrumb = %q, want OSC 8 link %q", breadcrumb, wantLink)
	}
}

func TestModel_Breadcrumb_DoesNotLinkUntrustedPullRequestURL(t *testing.T) {
	m := newTestModel(simpleTree(), FromInspect)
	m.tree.ApplyEvent(RawEvent{Type: "pull_request_recorded", Data: map[string]any{
		"url": "https://github.com/Codagent-AI/agent-runner/pull/62\x1b]8;;https://evil.example\x1b\\",
	}})

	breadcrumb := m.renderBreadcrumb()
	if strings.Contains(breadcrumb, "\x1b]8;;") {
		t.Fatalf("breadcrumb contains OSC 8 sequence for untrusted URL: %q", breadcrumb)
	}
	if got := tuistyle.Sanitize(breadcrumb); !strings.Contains(got, "PR") {
		t.Fatalf("breadcrumb = %q, want plain PR label", got)
	}
}

// linkedBreadcrumb renders the breadcrumb for a recorded pull request URL.
func linkedBreadcrumb(t *testing.T, url string) string {
	t.Helper()
	m := newTestModel(simpleTree(), FromInspect)
	m.tree.ApplyEvent(RawEvent{Type: "pull_request_recorded", Data: map[string]any{"url": url}})
	return m.renderBreadcrumb()
}

func TestModel_Breadcrumb_LinksNonGitHubPullRequestURL(t *testing.T) {
	url := "https://gitlab.com/example/project/-/merge_requests/42"
	breadcrumb := linkedBreadcrumb(t, url)

	wantLink := "\x1b]8;;" + url + "\x1b\\PR\x1b]8;;\x1b\\"
	if !strings.Contains(breadcrumb, wantLink) {
		t.Fatalf("breadcrumb = %q, want OSC 8 link %q", breadcrumb, wantLink)
	}
}

func TestModel_Breadcrumb_NumbersEnterprisePullRequestPath(t *testing.T) {
	url := "https://github.example.com/team/repo/pull/17"
	breadcrumb := linkedBreadcrumb(t, url)

	if got := tuistyle.Sanitize(breadcrumb); !strings.Contains(got, "PR #17") {
		t.Fatalf("breadcrumb = %q, want numbered label for a /pull/<n> path", got)
	}
	if !strings.Contains(breadcrumb, "\x1b]8;;"+url+"\x1b\\") {
		t.Fatalf("breadcrumb = %q, want OSC 8 link to %q", breadcrumb, url)
	}
}

func TestModel_Breadcrumb_LinksGitHubURLWithQueryAndFragment(t *testing.T) {
	url := "https://github.com/Codagent-AI/agent-runner/pull/62#discussion_r1"
	breadcrumb := linkedBreadcrumb(t, url)

	if !strings.Contains(breadcrumb, "\x1b]8;;"+url+"\x1b\\") {
		t.Fatalf("breadcrumb = %q, want the recorded URL linked verbatim", breadcrumb)
	}
}

func TestModel_Breadcrumb_DoesNotLinkNonHTTPSURL(t *testing.T) {
	for _, url := range []string{
		"http://github.com/Codagent-AI/agent-runner/pull/62",
		"javascript:alert(1)",
		"file:///etc/passwd",
	} {
		breadcrumb := linkedBreadcrumb(t, url)
		if strings.Contains(breadcrumb, "\x1b]8;;") {
			t.Errorf("url %q: breadcrumb contains OSC 8 sequence, want none: %q", url, breadcrumb)
		}
		if got := tuistyle.Sanitize(breadcrumb); !strings.Contains(got, "PR") {
			t.Errorf("url %q: breadcrumb = %q, want plain PR label", url, got)
		}
	}
}

func TestModel_Breadcrumb_DoesNotLinkURLWithUserinfo(t *testing.T) {
	breadcrumb := linkedBreadcrumb(t, "https://user:pass@evil.example/team/repo/pull/1")
	if strings.Contains(breadcrumb, "\x1b]8;;") {
		t.Fatalf("breadcrumb contains OSC 8 sequence for userinfo URL: %q", breadcrumb)
	}
}

func TestModel_Breadcrumb_ShowsStartRun_WhenFromDefinition(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusInProgress
	m := newTestModel(tree, FromDefinition)

	bc := m.renderBreadcrumb()
	if !containsString(bc, "r to start run") {
		t.Errorf("breadcrumb should show '(r to start run)' for definition view: %q", bc)
	}
	if containsString(bc, "r to resume") {
		t.Errorf("breadcrumb should not show '(r to resume)' for definition view: %q", bc)
	}
}

func TestModel_Breadcrumb_HidesAffordance_WhenCompleted(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusSuccess
	m := newTestModel(tree, FromList)

	bc := m.renderBreadcrumb()
	if containsString(bc, "r to resume") {
		t.Errorf("breadcrumb should not show '(r to resume)' for completed run: %q", bc)
	}
}

func TestModel_Breadcrumb_ShowsAffordance_WhenFailed(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusFailed
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"

	bc := m.renderBreadcrumb()
	if !containsString(bc, "r to resume") {
		t.Errorf("breadcrumb should show '(r to resume)' for failed run: %q", bc)
	}
}

func TestModel_Breadcrumb_HidesAffordance_WhenRunning(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true

	bc := m.renderBreadcrumb()
	if containsString(bc, "r to resume") {
		t.Errorf("breadcrumb should not show '(r to resume)' while running: %q", bc)
	}
}

func TestModel_Breadcrumb_RunningLabelDoesNotBlinkOff(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true
	m.pulsePhase = 1.5 * math.Pi

	bc := stripANSI(m.renderBreadcrumb())
	if !strings.Contains(bc, "running") {
		t.Fatalf("breadcrumb should keep showing running while step-list dot blinks, got %q", bc)
	}
}

func TestModel_Breadcrumb_ActiveLabelDoesNotBlinkOff(t *testing.T) {
	tree := simpleTree()
	m := newTestModel(tree, FromList)
	m.active = true
	m.pulsePhase = 1.5 * math.Pi

	bc := stripANSI(m.renderBreadcrumb())
	if !strings.Contains(bc, "active") {
		t.Fatalf("breadcrumb should keep showing active while step-list dot blinks, got %q", bc)
	}
}

func TestFormatLiveElapsed(t *testing.T) {
	start := time.Date(2026, 4, 27, 20, 48, 0, 0, time.UTC)
	tests := []struct {
		name string
		now  time.Time
		want string
	}{
		{
			name: "minutes and seconds",
			now:  start.Add(18*time.Minute + 40*time.Second),
			want: "elapsed 18m 40s",
		},
		{
			name: "whole seconds under one minute",
			now:  start.Add(3*time.Second + 500*time.Millisecond),
			want: "elapsed 3s",
		},
		{
			name: "subsecond elapsed",
			now:  start.Add(500 * time.Millisecond),
			want: "elapsed 0s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatLiveElapsed(start, tt.now); got != tt.want {
				t.Fatalf("formatLiveElapsed() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestModel_Breadcrumb_RunningShowsElapsedInsteadOfStarted(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true
	m.startTime = time.Now().Add(-(18*time.Minute + 40*time.Second))

	bc := stripANSI(m.renderBreadcrumb())
	if !strings.Contains(bc, "elapsed 18m") {
		t.Fatalf("breadcrumb should show live elapsed time while running, got %q", bc)
	}
	if strings.Contains(bc, "started") {
		t.Fatalf("breadcrumb should not show started time while running, got %q", bc)
	}
}

func TestModel_Breadcrumb_ActiveShowsElapsedInsteadOfStarted(t *testing.T) {
	tree := simpleTree()
	m := newTestModel(tree, FromList)
	m.active = true
	m.startTime = time.Now().Add(-(2*time.Minute + 3*time.Second))

	bc := stripANSI(m.renderBreadcrumb())
	if !strings.Contains(bc, "elapsed 2m") {
		t.Fatalf("breadcrumb should show live elapsed time while active, got %q", bc)
	}
	if strings.Contains(bc, "started") {
		t.Fatalf("breadcrumb should not show started time while active, got %q", bc)
	}
}

func TestModel_HelpBar_ShowsRBinding_WhenInactive(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusInProgress
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"

	help := m.renderHelpBar()
	if !containsString(help, "r resume") {
		t.Errorf("help bar should show 'r resume' for inactive run: %q", help)
	}
}

func TestModel_HelpBar_ShowsRBinding_WhenCompletedRunHasAgentSession(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusSuccess
	m := newTestModel(tree, FromList)

	help := m.renderHelpBar()
	if !containsString(help, "r resume") {
		t.Errorf("help bar should show 'r resume' for completed run with agent session: %q", help)
	}
}

func TestModel_HelpBar_HidesRBinding_WhenCompletedRunHasNoAgentSession(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	root.Children = []*StepNode{{ID: "archive", Type: NodeShell, Status: StatusSuccess, Parent: root}}
	m := newTestModel(&Tree{Root: root}, FromList)

	help := m.renderHelpBar()
	if containsString(help, "r resume") {
		t.Errorf("help bar should not show 'r resume' for completed run with no agent session: %q", help)
	}
}

func TestModel_HelpBar_ShowsRBinding_WhenFailedRunHasNoAgentSession(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusFailed}
	root.Children = []*StepNode{{ID: "archive", Type: NodeShell, Status: StatusFailed, Parent: root}}
	m := newTestModel(&Tree{Root: root}, FromList)
	m.sessionDir = "/runs/my-run-id"

	help := m.renderHelpBar()
	if !containsString(help, "r resume") {
		t.Errorf("help bar should show 'r resume' for failed run: %q", help)
	}
}

func TestModel_HelpBar_ShowsDBinding_WhenInactive(t *testing.T) {
	tree := simpleTree()
	tree.Root.Status = StatusFailed
	m := newTestModel(tree, FromList)
	m.sessionDir = "/runs/my-run-id"

	help := m.renderHelpBar()
	if !containsString(help, "d debug") {
		t.Errorf("help bar should show 'd debug' for inactive run: %q", help)
	}
}

func TestModel_HelpBar_HidesDBinding_WhenRunning(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true
	m.sessionDir = "/runs/my-run-id"

	help := m.renderHelpBar()
	if containsString(help, "d debug") {
		t.Errorf("help bar should hide 'd debug' while running: %q", help)
	}
}

func TestModel_HelpBar_ShowsDBinding_AfterLiveRunCompletes(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true
	m.sessionDir = "/runs/my-run-id"

	m.Update(liverun.ExecDoneMsg{Result: "failed"})

	help := m.renderHelpBar()
	if !containsString(help, "d debug") {
		t.Errorf("help bar should show 'd debug' after live run completes: %q", help)
	}
}

func TestModel_HelpBar_ShowsJKScroll(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)

	help := m.renderHelpBar()
	if !containsString(help, "j/k scroll") {
		t.Errorf("help bar should show 'j/k scroll': %q", help)
	}
	if containsString(help, "pgup") || containsString(help, "pgdn") {
		t.Errorf("help bar should not mention pgup/pgdn: %q", help)
	}
}

// t key is removed; help bar must not mention "t tail".
func TestModel_HelpBar_NoTailHint(t *testing.T) {
	m := newLiveModelWithFlags()

	help := m.renderHelpBar()
	if containsString(help, "t tail") {
		t.Errorf("help bar should not show 't tail' (key removed): %q", help)
	}
}

func TestModel_DrillIntoLoop(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)

	// Move to loop step (index 2)
	m.cursor = 2

	// Enter drills into loop
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.path) != 2 {
		t.Fatalf("path len = %d, want 2", len(m.path))
	}
	if m.path[1].Type != NodeLoop {
		t.Fatalf("path[1] type = %d, want NodeLoop", m.path[1].Type)
	}
	children := m.currentChildren()
	if len(children) != 2 {
		t.Fatalf("loop children = %d, want 2", len(children))
	}
	if children[0].Type != NodeIteration {
		t.Fatalf("first child type = %d, want NodeIteration", children[0].Type)
	}
}

func TestModel_DrillIntoIterationChildren(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.cursor = 2
	m.Update(tea.KeyMsg{Type: tea.KeyEnter}) // into loop

	// Enter on iter 1 drills into its children
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.path) != 3 {
		t.Fatalf("path len = %d, want 3", len(m.path))
	}
	children := m.currentChildren()
	if len(children) != 1 || children[0].ID != "run-task" {
		t.Fatalf("iter children: got %v, want [run-task]", children)
	}
}

func TestModel_DrillOut_Esc(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.cursor = 2
	m.Update(tea.KeyMsg{Type: tea.KeyEnter}) // into loop

	if len(m.path) != 2 {
		t.Fatalf("path len after drill in = %d, want 2", len(m.path))
	}

	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if len(m.path) != 1 {
		t.Fatalf("path len after esc = %d, want 1", len(m.path))
	}
	// Cursor should be on the loop step (index 2)
	if m.cursor != 2 {
		t.Fatalf("cursor after drill out = %d, want 2", m.cursor)
	}
}

func TestModel_Esc_AtTop_FromList_EmitsBackMsg(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatal("esc at top level should produce a cmd")
	}
	msg := cmd()
	if _, ok := msg.(BackMsg); !ok {
		t.Fatalf("expected BackMsg, got %T", msg)
	}
}

func TestModel_Esc_AtTop_FromInspect_EmitsExitMsg(t *testing.T) {
	m := newTestModel(simpleTree(), FromInspect)

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatal("esc at top level should produce a cmd")
	}
	msg := cmd()
	exitMsg, ok := msg.(ExitMsg)
	if !ok {
		t.Fatalf("expected ExitMsg, got %T", msg)
	}
	if !exitMsg.UserRequested {
		t.Fatal("esc from inspect should emit a user-requested ExitMsg")
	}
}

func TestModel_Q_EmitsExitMsg(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.cursor = 2
	m.Update(tea.KeyMsg{Type: tea.KeyEnter}) // drill into loop

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd == nil {
		t.Fatal("q should produce a cmd")
	}
	msg := cmd()
	exitMsg, ok := msg.(ExitMsg)
	if !ok {
		t.Fatalf("expected ExitMsg, got %T", msg)
	}
	if !exitMsg.UserRequested {
		t.Fatal("q should emit a user-requested ExitMsg")
	}
	if !m.ExitRequested() {
		t.Fatal("q should mark exit requested")
	}
}

// In the live-run path runview.Model is the top-level bubbletea model (no
// switcher wrap), so it must self-quit when it receives its own ExitMsg.
func TestModel_ExitMsg_ReturnsQuit(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)

	_, cmd := m.Update(ExitMsg{})
	if cmd == nil {
		t.Fatal("ExitMsg should produce a cmd that quits the program")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg from cmd, got %T", cmd())
	}
}

func TestModel_UserRequestedExitMsgMarksExitRequested(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)

	m2, _ := m.Update(ExitMsg{UserRequested: true})
	m = m2.(*Model)
	if !m.ExitRequested() {
		t.Fatal("user-requested ExitMsg should mark exit requested")
	}
}

func TestModel_AutomaticExitMsgDoesNotMarkExitRequested(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)

	m2, _ := m.Update(ExitMsg{})
	m = m2.(*Model)
	if m.ExitRequested() {
		t.Fatal("automatic ExitMsg should not mark exit requested")
	}
}

func TestModel_Enter_AgentStep_EmitsResumeMsg(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.cursor = 1 // agent step with SessionID

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter on agent step should produce a cmd")
	}
	msg := cmd()
	resume, ok := msg.(ResumeMsg)
	if !ok {
		t.Fatalf("expected ResumeMsg, got %T", msg)
	}
	if resume.SessionID != "session-abc-123" {
		t.Fatalf("session ID = %q, want %q", resume.SessionID, "session-abc-123")
	}
	if resume.AgentCLI != "claude" {
		t.Fatalf("agent CLI = %q, want %q", resume.AgentCLI, "claude")
	}
}

func TestModel_Enter_AgentStep_LiveRun_NoResume(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)
	m.running = true
	m.cursor = 1 // agent step with SessionID

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("enter on agent step during live run should be no-op (agent session is owned by the runner)")
	}
}

func TestModel_Enter_AgentStep_ActiveRun_NoResume(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.active = true
	m.tree.Root.Children[1].Status = StatusSuccess
	m.cursor = 1 // agent step with SessionID

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("enter on agent step in active run should be no-op")
	}
}

func TestModel_Enter_AgentStep_NoSessionID_NoOp(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	// Modify agent to have no session ID
	m.tree.Root.Children[1].SessionID = ""
	m.cursor = 1

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("enter on agent step without session ID should be no-op")
	}
}

func TestModel_Enter_AgentStep_InSubWorkflow_EmitsResumeMsg(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	subwf := &StepNode{
		ID:             "impl",
		Type:           NodeSubWorkflow,
		Status:         StatusSuccess,
		Parent:         root,
		StaticWorkflow: "impl.yaml",
		SubLoaded:      true,
	}
	agent := &StepNode{
		ID:        "generate-code",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "claude",
		SessionID: "nested-session-1",
	}
	subwf.Children = []*StepNode{agent}
	root.Children = []*StepNode{subwf}

	m := newTestModel(&Tree{Root: root}, FromList)
	// Drill into the sub-workflow
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	// Now inside the sub-workflow; cursor should be on agent step
	sel := m.selectedNode()
	if sel == nil || sel.ID != "generate-code" {
		t.Fatalf("expected selected node 'generate-code', got %v", sel)
	}

	// Press Enter on the nested agent step
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter on nested agent step should produce a ResumeMsg cmd")
	}
	msg := cmd()
	resume, ok := msg.(ResumeMsg)
	if !ok {
		t.Fatalf("expected ResumeMsg, got %T", msg)
	}
	if resume.SessionID != "nested-session-1" {
		t.Fatalf("session ID = %q, want %q", resume.SessionID, "nested-session-1")
	}
}

func TestModel_Enter_AgentStep_InSubWorkflow_HelpBar(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	subwf := &StepNode{
		ID:             "impl",
		Type:           NodeSubWorkflow,
		Status:         StatusSuccess,
		Parent:         root,
		StaticWorkflow: "impl.yaml",
		SubLoaded:      true,
	}
	agent := &StepNode{
		ID:        "generate-code",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "claude",
		SessionID: "nested-session-1",
	}
	subwf.Children = []*StepNode{agent}
	root.Children = []*StepNode{subwf}

	m := newTestModel(&Tree{Root: root}, FromList)
	// Drill into the sub-workflow
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})

	help := m.renderHelpBar()
	if !containsString(help, "enter resume") {
		t.Errorf("help bar should show 'enter resume' for nested agent step: %q", help)
	}
}

func TestModel_Enter_AgentStep_InSubWorkflow_DetailPane(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	subwf := &StepNode{
		ID:             "impl",
		Type:           NodeSubWorkflow,
		Status:         StatusSuccess,
		Parent:         root,
		StaticWorkflow: "impl.yaml",
		SubLoaded:      true,
	}
	agent := &StepNode{
		ID:        "generate-code",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "claude",
		SessionID: "nested-session-1",
	}
	subwf.Children = []*StepNode{agent}
	root.Children = []*StepNode{subwf}

	m := newTestModel(&Tree{Root: root}, FromList)
	// Drill into the sub-workflow
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})

	view := m.View()
	if !containsString(view, "resume session") {
		t.Errorf("detail pane should show 'resume session' for nested agent step")
	}
}

func TestModel_Enter_AgentStep_InSubWorkflow_LiveRunAfterCompletion(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	subwf := &StepNode{
		ID:             "impl",
		Type:           NodeSubWorkflow,
		Status:         StatusSuccess,
		Parent:         root,
		StaticWorkflow: "impl.yaml",
		SubLoaded:      true,
	}
	agent := &StepNode{
		ID:        "generate-code",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "claude",
		SessionID: "nested-session-1",
	}
	subwf.Children = []*StepNode{agent}
	root.Children = []*StepNode{subwf}

	m := newTestModel(&Tree{Root: root, MetricsCaptured: true}, FromLiveRun)
	m.running = true

	// Simulate run completion
	m.Update(liverun.ExecDoneMsg{Result: "success"})

	if m.showSummary {
		t.Fatal("successful completion unexpectedly showed summary")
	}

	// Drill into the sub-workflow
	m.cursor = 0 // subwf is the only child at root level
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	sel := m.selectedNode()
	if sel == nil || sel.ID != "generate-code" {
		t.Fatalf("expected selected node 'generate-code', got %v", sel)
	}

	// Press Enter on the nested agent step
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter on nested agent step after live run completion should produce ResumeMsg")
	}
	msg := cmd()
	resume, ok := msg.(ResumeMsg)
	if !ok {
		t.Fatalf("expected ResumeMsg, got %T", msg)
	}
	if resume.SessionID != "nested-session-1" {
		t.Fatalf("session ID = %q, want %q", resume.SessionID, "nested-session-1")
	}
}

func TestModel_Enter_CompletedAgentStep_InSubWorkflow_DuringLiveRun_NoResume(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	subwf := &StepNode{
		ID:             "impl",
		Type:           NodeSubWorkflow,
		Status:         StatusSuccess,
		Parent:         root,
		StaticWorkflow: "impl.yaml",
		SubLoaded:      true,
	}
	agent := &StepNode{
		ID:        "generate-code",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "claude",
		SessionID: "nested-session-1",
	}
	subwf.Children = []*StepNode{agent}
	nextStep := &StepNode{
		ID:     "finalize",
		Type:   NodeShell,
		Status: StatusInProgress,
		Parent: root,
	}
	root.Children = []*StepNode{subwf, nextStep}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true

	// Drill into the completed sub-workflow
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	sel := m.selectedNode()
	if sel == nil || sel.ID != "generate-code" {
		t.Fatalf("expected selected node 'generate-code', got %v", sel)
	}

	// Press Enter on the completed agent step. Even though this step is done,
	// the live runner still owns the workflow terminal/session boundary.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("enter on completed agent step during live run should be no-op")
	}
}

func TestModel_Enter_CompletedAgentStep_DuringLiveRun_HelpBar(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	subwf := &StepNode{
		ID:             "impl",
		Type:           NodeSubWorkflow,
		Status:         StatusSuccess,
		Parent:         root,
		StaticWorkflow: "impl.yaml",
		SubLoaded:      true,
	}
	agent := &StepNode{
		ID:        "generate-code",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "claude",
		SessionID: "nested-session-1",
	}
	subwf.Children = []*StepNode{agent}
	nextStep := &StepNode{
		ID:     "finalize",
		Type:   NodeShell,
		Status: StatusInProgress,
		Parent: root,
	}
	root.Children = []*StepNode{subwf, nextStep}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true

	// Drill into the completed sub-workflow
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})

	help := m.renderHelpBar()
	if containsString(help, "enter resume") {
		t.Errorf("help bar should hide 'enter resume' for completed agent step during live run: %q", help)
	}
}

func TestModel_Enter_CompletedAgentStep_DuringLiveRun_DetailPane(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	subwf := &StepNode{
		ID:             "impl",
		Type:           NodeSubWorkflow,
		Status:         StatusSuccess,
		Parent:         root,
		StaticWorkflow: "impl.yaml",
		SubLoaded:      true,
	}
	agent := &StepNode{
		ID:        "generate-code",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    subwf,
		AgentCLI:  "claude",
		SessionID: "nested-session-1",
	}
	subwf.Children = []*StepNode{agent}
	nextStep := &StepNode{
		ID:     "finalize",
		Type:   NodeShell,
		Status: StatusInProgress,
		Parent: root,
	}
	root.Children = []*StepNode{subwf, nextStep}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true
	m.altScreen = true

	// Drill into the completed sub-workflow
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})

	view := m.View()
	if containsString(view, "resume session") {
		t.Errorf("detail pane should hide 'resume session' for completed agent step during live run")
	}
}

func TestModel_Enter_InProgressAgentStep_DuringLiveRun_NoResume(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	agent := &StepNode{
		ID:        "implement",
		Type:      NodeHeadlessAgent,
		Status:    StatusInProgress,
		Parent:    root,
		AgentCLI:  "claude",
		SessionID: "session-in-progress",
	}
	root.Children = []*StepNode{agent}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("enter on in-progress agent step during live run should be no-op " +
			"(session is owned by the runner)")
	}
}

func TestModel_Enter_ShellStep_NoOp(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.cursor = 0 // shell step

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("enter on shell step should be no-op")
	}
}

func TestModel_LegendToggle(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)

	if m.showLegend {
		t.Fatal("legend should start hidden")
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("?")})
	if !m.showLegend {
		t.Fatal("? should show legend")
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("?")})
	if m.showLegend {
		t.Fatal("? again should hide legend")
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("?")})
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.showLegend {
		t.Fatal("esc should hide legend")
	}
}

func TestModel_View_Renders(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	output := m.View()

	if output == "" {
		t.Fatal("View should produce output")
	}

	checks := []string{"test-workflow", "build", "implement", "tasks"}
	for _, check := range checks {
		if !containsString(output, check) {
			t.Errorf("View output missing %q", check)
		}
	}
}

func TestModel_View_LegendOverlay(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.showLegend = true
	output := m.View()

	checks := []string{"Legend", "running", "pending", "success", "failed", "skipped", "shell", "headless agent"}
	for _, check := range checks {
		if !containsString(output, check) {
			t.Errorf("Legend overlay missing %q", check)
		}
	}
}

func TestModel_AutoFlatten(t *testing.T) {
	root := &StepNode{
		ID:     "wf",
		Type:   NodeRoot,
		Status: StatusInProgress,
	}
	loop := &StepNode{
		ID:          "my-loop",
		Type:        NodeLoop,
		Status:      StatusInProgress,
		Parent:      root,
		AutoFlatten: true,
	}
	subwf := &StepNode{
		ID:                 "impl",
		Type:               NodeSubWorkflow,
		Status:             StatusInProgress,
		Parent:             nil, // set below
		StaticWorkflow:     "impl.yaml",
		StaticWorkflowPath: "/repo/workflows/impl.yaml",
		SubLoaded:          true,
	}
	subChild := &StepNode{
		ID:     "step-a",
		Type:   NodeShell,
		Status: StatusPending,
		Parent: subwf,
	}
	subwf.Children = []*StepNode{subChild}

	iter := &StepNode{
		ID:             "my-loop",
		Type:           NodeIteration,
		Status:         StatusInProgress,
		Parent:         loop,
		IterationIndex: 0,
		BindingValue:   "foo.md",
		FlattenTarget:  subwf,
		Children:       []*StepNode{subwf},
	}
	subwf.Parent = iter
	loop.Children = []*StepNode{iter}
	root.Children = []*StepNode{loop}

	tree := &Tree{Root: root}
	m := newTestModel(tree, FromList)

	// Drill into loop
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.path) != 2 {
		t.Fatalf("after entering loop: path len = %d, want 2", len(m.path))
	}

	// Enter on iteration should auto-flatten past sub-workflow
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.path) != 3 {
		t.Fatalf("after entering iteration: path len = %d, want 3", len(m.path))
	}

	// Current container should be the sub-workflow (FlattenTarget)
	container := m.currentContainer()
	if container.Type != NodeSubWorkflow {
		t.Fatalf("current container = %d, want NodeSubWorkflow", container.Type)
	}
	children := m.currentChildren()
	if len(children) != 1 || children[0].ID != "step-a" {
		t.Fatalf("children = %v, want [step-a]", children)
	}

	// Breadcrumb should NOT contain the sub-workflow step
	breadcrumb := m.renderBreadcrumb()
	if containsString(breadcrumb, "impl") {
		t.Error("breadcrumb should not contain the flattened sub-workflow name")
	}
	if !containsString(breadcrumb, "iter 1") {
		t.Error("breadcrumb should contain iter 1")
	}
}

func TestModel_SubWorkflowHeader(t *testing.T) {
	root := &StepNode{
		ID:     "wf",
		Type:   NodeRoot,
		Status: StatusInProgress,
	}
	subwf := &StepNode{
		ID:                 "verify",
		Type:               NodeSubWorkflow,
		Status:             StatusInProgress,
		Parent:             root,
		StaticWorkflow:     "verify.yaml",
		StaticWorkflowPath: "/repo/workflows/verify.yaml",
		SubLoaded:          true,
		InterpolatedParams: map[string]string{"task_file": "task.md"},
	}
	child := &StepNode{
		ID:     "check",
		Type:   NodeShell,
		Status: StatusPending,
		Parent: subwf,
	}
	subwf.Children = []*StepNode{child}
	root.Children = []*StepNode{subwf}
	tree := &Tree{Root: root}
	m := newTestModel(tree, FromList)

	// Drill into sub-workflow
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})

	header := m.renderSubWorkflowHeader()
	if header == "" {
		t.Fatal("sub-workflow header should be shown when drilled into a sub-workflow")
	}
	if !containsString(header, "workflow:") {
		t.Error("header should contain 'workflow:'")
	}
	if !containsString(header, "task_file") {
		t.Error("header should contain param name")
	}
}

func TestModel_BodyHeightMatchesSubWorkflowHeaderLines(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	subwf := &StepNode{
		ID:             "verify",
		Type:           NodeSubWorkflow,
		Status:         StatusInProgress,
		Parent:         root,
		StaticWorkflow: "verify.yaml",
		SubLoaded:      true,
	}
	subwf.Children = []*StepNode{{ID: "check", Type: NodeShell, Status: StatusPending, Parent: subwf}}
	root.Children = []*StepNode{subwf}

	m := newTestModel(&Tree{Root: root}, FromList)
	m.termHeight = 30
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})

	if got, want := m.bodyHeight(), 19; got != want {
		t.Fatalf("bodyHeight without params = %d, want %d", got, want)
	}

	subwf.InterpolatedParams = map[string]string{"task_file": "task.md"}
	if got, want := m.bodyHeight(), 18; got != want {
		t.Fatalf("bodyHeight with params = %d, want %d", got, want)
	}
}

func TestOutput_SanitizeUTF8(t *testing.T) {
	valid := "hello world"
	if got := sanitizeUTF8(valid); got != valid {
		t.Errorf("sanitizeUTF8(%q) = %q, want %q", valid, got, valid)
	}

	invalid := "hello\x80world"
	got := sanitizeUTF8(invalid)
	want := "hello\uFFFDworld"
	if got != want {
		t.Errorf("sanitizeUTF8 with invalid byte: got %q, want %q", got, want)
	}
}

func TestOutput_TruncateOutput(t *testing.T) {
	small := "line1\nline2\nline3"
	result := truncateOutput(small)
	if result.Truncated {
		t.Error("small output should not be truncated")
	}
	if result.TotalLines != 3 {
		t.Errorf("total lines = %d, want 3", result.TotalLines)
	}

	// Generate large output
	var lines []string
	for i := 0; i < 3000; i++ {
		lines = append(lines, "line")
	}
	large := ""
	for _, l := range lines {
		large += l + "\n"
	}
	result = truncateOutput(large)
	if !result.Truncated {
		t.Error("large output should be truncated")
	}
	if len(result.Lines) != tailLines {
		t.Errorf("shown lines = %d, want %d", len(result.Lines), tailLines)
	}
	banner := result.banner()
	if banner == "" {
		t.Error("banner should not be empty for truncated output")
	}
	if !containsString(banner, "press g to load all") {
		t.Error("banner should contain load hint")
	}
}

func TestModel_LoadFull(t *testing.T) {
	tree := simpleTree()
	// Give the shell step some output
	tree.Root.Children[0].Stdout = generateLargeOutput(3000)
	m := newTestModel(tree, FromList)
	m.cursor = 0

	step := tree.Root.Children[0]
	if m.loadedFull[step.NodeKey()] {
		t.Fatal("should not be loaded full initially")
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("g")})
	if !m.loadedFull[step.NodeKey()] {
		t.Fatal("g should mark step as loaded full")
	}
}

func TestModel_LoadFullReloadsCompletePersistedOutput(t *testing.T) {
	sessionDir := t.TempDir()
	step := &StepNode{
		ID:           "large-output",
		Type:         NodeScript,
		Status:       StatusSuccess,
		OutputPrefix: "[large-output]",
	}
	root := &StepNode{ID: "root", Type: NodeRoot, Status: StatusSuccess, Children: []*StepNode{step}}
	step.Parent = root
	prefix := sanitizeOutputPrefixForTest(step.OutputPrefix)
	fullOutput := "first persisted line\n" + strings.Repeat("middle persisted output\n", maxOutputLines+100) + "last persisted line\n"
	writeFile(t, filepath.Join(sessionDir, "output", prefix+".out"), fullOutput)

	m := newTestModel(&Tree{Root: root}, FromInspect)
	m.sessionDir = sessionDir
	m.setSelected(step)
	_ = m.selectedStepDetailText()
	if strings.Contains(step.Stdout, "first persisted line") {
		t.Fatal("bounded historical read unexpectedly retained the oldest output")
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("g")})

	if !m.loadedFull[step.NodeKey()] {
		t.Fatal("g should mark step as loaded full")
	}
	if !strings.Contains(step.Stdout, "first persisted line") || !strings.Contains(step.Stdout, "last persisted line") {
		t.Fatalf("g did not reload complete persisted output: bytes=%d", len(step.Stdout))
	}
}

// TestModel_LoadFull_DoesNotCrossContaminateByID verifies that pressing g on one
// step does not mark a different step with the same ID as loaded-full.
// Iteration nodes reuse the loop ID (ensureIteration sets ID: loop.ID), so this
// was a real bug when loadedFull was keyed by node.ID instead of *StepNode.
func TestModel_LoadFull_DoesNotCrossContaminateByID(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	loop := &StepNode{ID: "tasks", Type: NodeLoop, Status: StatusInProgress, Parent: root}

	// Two shell steps in different iterations but with the same ID — just like
	// cloneTemplate produces when seeding iteration children from the loop body.
	step0 := &StepNode{
		ID:     "run", // same ID as step1
		Type:   NodeShell,
		Status: StatusSuccess,
		Stdout: generateLargeOutput(3000),
	}
	step1 := &StepNode{
		ID:     "run", // same ID as step0
		Type:   NodeShell,
		Status: StatusSuccess,
	}
	iter0 := &StepNode{ID: "tasks", Type: NodeIteration, Status: StatusSuccess, Parent: loop, IterationIndex: 0}
	iter1 := &StepNode{ID: "tasks", Type: NodeIteration, Status: StatusSuccess, Parent: loop, IterationIndex: 1}
	step0.Parent = iter0
	step1.Parent = iter1
	iter0.Children = []*StepNode{step0}
	iter1.Children = []*StepNode{step1}
	loop.Children = []*StepNode{iter0, iter1}
	root.Children = []*StepNode{loop}

	m := newTestModel(&Tree{Root: root}, FromList)

	// Drill into the loop, then into iter0, select step0 and press g.
	m.cursor = 0 // loop
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.cursor = 0 // iter0
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.cursor = 0 // step0
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("g")})

	if !m.loadedFull[step0.NodeKey()] {
		t.Error("step0 should be marked loadedFull")
	}
	if m.loadedFull[step1.NodeKey()] {
		t.Error("step1 should NOT be marked loadedFull (same ID, different pointer)")
	}
}

func TestModel_LoadFull_PersistsAcrossEquivalentTreeRebuild(t *testing.T) {
	build := func() (*Tree, *StepNode, *StepNode, *StepNode) {
		root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
		loop := &StepNode{ID: "tasks", Type: NodeLoop, Status: StatusInProgress, Parent: root}
		iter := &StepNode{ID: "tasks", Type: NodeIteration, Status: StatusSuccess, Parent: loop, IterationIndex: 0}
		step := &StepNode{
			ID:     "run",
			Type:   NodeShell,
			Status: StatusSuccess,
			Parent: iter,
			Stdout: generateLargeOutput(3000),
		}
		iter.Children = []*StepNode{step}
		loop.Children = []*StepNode{iter}
		root.Children = []*StepNode{loop}
		return &Tree{Root: root}, loop, iter, step
	}

	tree1, _, _, step1 := build()
	m := newTestModel(tree1, FromList)
	m.cursor = 0
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.cursor = 0
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m.cursor = 0
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("g")})

	if !m.loadedFull[step1.NodeKey()] {
		t.Fatal("step should be marked loaded full before tree rebuild")
	}

	tree2, loop2, iter2, _ := build()
	m.tree = tree2
	m.path = []*StepNode{tree2.Root, loop2, iter2}
	m.cursor = 0

	if m.selectedNodeHasTruncatedOutput() {
		t.Fatal("loaded-full state should survive an equivalent tree rebuild")
	}
}

// TestModel_KScroll_AfterAutoScroll_IsEffective verifies that pressing k after
// an auto-scroll (which sets detailOffset to math.MaxInt32) produces a meaningful
// decrease in detailOffset — not just MaxInt32 − 1.
func TestModel_KScroll_AfterAutoScroll_IsEffective(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	step := &StepNode{
		ID:     "build",
		Type:   NodeShell,
		Status: StatusSuccess,
		Parent: root,
		Stdout: generateLargeOutput(100), // enough lines to make maxOffset > 0
	}
	root.Children = []*StepNode{step}
	m := newTestModel(&Tree{Root: root}, FromList)
	m.termHeight = 20 // small height so maxOffset > 0

	// Simulate the auto-scroll sentinel (as set by handleOutputChunkMsg).
	m.detailOffset = math.MaxInt32
	lineCount := m.rebuildDetail()
	m.clampDetailOffset(lineCount) // fix should ensure this runs in the real code path too

	preK := m.detailOffset
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})

	if m.detailOffset >= preK {
		t.Fatalf("k did not decrease detailOffset: before=%d after=%d", preK, m.detailOffset)
	}
	// After fix the offset should be well below the MaxInt32 range.
	if m.detailOffset > 10_000 {
		t.Fatalf("detailOffset still huge after k (%d); MaxInt32 sentinel was not clamped", m.detailOffset)
	}
}

func TestModel_SelectedNodeHasTruncatedOutput_StderrOnly(t *testing.T) {
	tree := simpleTree()
	tree.Root.Children[0].Stdout = ""
	tree.Root.Children[0].Stderr = generateLargeOutput(3000)

	m := newTestModel(tree, FromList)
	m.cursor = 0

	if !m.selectedNodeHasTruncatedOutput() {
		t.Fatal("stderr-only truncated output should advertise the g key")
	}
}

// ---- Live-run tests ----

func liveTree() *Tree {
	root := &StepNode{
		ID:     "live-workflow",
		Type:   NodeRoot,
		Status: StatusInProgress,
	}
	shell := &StepNode{
		ID:            "build",
		Type:          NodeShell,
		Status:        StatusInProgress,
		Parent:        root,
		StaticCommand: "make",
	}
	root.Children = []*StepNode{shell}
	return &Tree{Root: root}
}

func newLiveModel() *Model {
	tree := liveTree()
	return &Model{
		tree:       tree,
		entered:    FromLiveRun,
		path:       []*StepNode{tree.Root},
		loadedFull: make(map[string]bool),
		termWidth:  120,
		termHeight: 40,
		running:    true,
		altScreen:  true,
	}
}

func TestModel_LiveRun_OutputChunk(t *testing.T) {
	m := newLiveModel()
	shell := m.tree.Root.Children[0]

	// Audit prefix for a top-level step "build" is "[build]"
	m.Update(liverun.OutputChunkMsg{StepPrefix: "[build]", Stream: "stdout", Bytes: []byte("hello\n")})
	m.Update(liverun.OutputChunkMsg{StepPrefix: "[build]", Stream: "stdout", Bytes: []byte("world\n")})

	if !containsString(shell.Stdout, "hello") {
		t.Errorf("stdout missing 'hello': %q", shell.Stdout)
	}
	if !containsString(shell.Stdout, "world") {
		t.Errorf("stdout missing 'world': %q", shell.Stdout)
	}
}

func TestModel_LiveRun_ExecDone_Success(t *testing.T) {
	m := newLiveModel()
	if !m.running {
		t.Fatal("expected running=true before ExecDoneMsg")
	}

	m.Update(liverun.ExecDoneMsg{Result: "success"})
	if m.running {
		t.Error("expected running=false after ExecDoneMsg")
	}
	if m.liveResult != "success" {
		t.Errorf("liveResult = %q, want 'success'", m.liveResult)
	}

	// Breadcrumb should show "completed"
	bc := m.renderBreadcrumb()
	if !containsString(bc, "completed") {
		t.Errorf("breadcrumb missing 'completed': %q", bc)
	}
}

func TestModel_LiveRun_ExecDone_DisplaysTerminalErrorWithoutChangingResult(t *testing.T) {
	m := newLiveModel()
	m.Update(liverun.ExecDoneMsg{Result: "success", Err: errors.New("restore terminal: injected failure")})

	if m.liveResult != "success" {
		t.Fatalf("liveResult = %q, want success", m.liveResult)
	}
	if !strings.Contains(m.notice, "restore terminal: injected failure") {
		t.Fatalf("notice = %q, want terminal error", m.notice)
	}
}

func TestModel_LiveRun_ExecDone_Failed(t *testing.T) {
	m := newLiveModel()
	m.Update(liverun.ExecDoneMsg{Result: "failed"})

	if m.running {
		t.Error("expected running=false after ExecDoneMsg")
	}
	bc := m.renderBreadcrumb()
	if !containsString(bc, "failed") {
		t.Errorf("breadcrumb missing 'failed': %q", bc)
	}
}

func TestModel_LiveRun_QuitConfirm_Shown(t *testing.T) {
	m := newLiveModel()

	// q while running should open confirmation modal
	m2, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	m = m2.(*Model)
	if !m.quitConfirming {
		t.Fatal("expected quitConfirming=true after q mid-run")
	}
	// View should render the confirmation text
	v := m.View()
	if !containsString(v, "still running") {
		t.Errorf("quit confirm view missing 'still running': %q", v)
	}
}

func TestModel_LiveRun_QuitConfirm_ActiveAgentSaysItWillBeStopped(t *testing.T) {
	m := newLiveModel()
	m.Update(liverun.ActiveAgentsMsg{Count: 1})

	m2, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	v := m2.(*Model).View()

	for _, want := range []string{"stop the active agent step", "agent-runner --resume"} {
		if !containsString(v, want) {
			t.Errorf("quit confirm view missing %q: %q", want, v)
		}
	}
	if containsString(v, "keeps running") {
		t.Errorf("quit confirm view promises the agent keeps running: %q", v)
	}
}

func TestModel_LiveRun_QuitConfirm_OtherSubprocessSaysItKeepsRunning(t *testing.T) {
	m := newLiveModel()
	m.Update(liverun.ActiveAgentsMsg{Count: 1})
	m.Update(liverun.ActiveAgentsMsg{Count: 0})

	m2, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	v := m2.(*Model).View()

	if !containsString(v, "keeps running in the background") {
		t.Errorf("quit confirm view does not say the active subprocess is orphaned: %q", v)
	}
	if containsString(v, "wait for the current step to finish") {
		t.Errorf("quit confirm view still claims Runner waits for the step: %q", v)
	}
}

func TestModel_LiveRun_CtrlCDoesNotExitWhileInteractiveChildOwnsTerminal(t *testing.T) {
	m := newLiveModel()
	m.Update(liverun.SuspendedMsg{})
	m2, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = m2.(*Model)
	if m.quitConfirming {
		t.Fatal("Ctrl+C should not open quit confirmation")
	}
	if cmd != nil {
		t.Fatalf("Ctrl+C command = %T, want nil while a live run is active", cmd)
	}
	if m.ExitRequested() {
		t.Fatal("Ctrl+C should not mark exit requested while a live run is active")
	}
}

func TestModel_LiveRun_CtrlCExitsWhileTUIOwnsTerminal(t *testing.T) {
	m := newLiveModel()

	m2, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = m2.(*Model)
	if cmd == nil {
		t.Fatal("Ctrl+C should quit while the live-run TUI owns the terminal")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected Ctrl+C command to quit, got %T", cmd())
	}
	if !m.ExitRequested() {
		t.Fatal("Ctrl+C should mark exit requested while the live-run TUI owns the terminal")
	}
}

func TestModel_LiveRun_QuitConfirm_EscAtTopLevel(t *testing.T) {
	m := newLiveModel()
	m2, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = m2.(*Model)
	if !m.quitConfirming {
		t.Fatal("expected quitConfirming=true after Esc at top level mid-run")
	}
}

func TestModel_LiveRun_QuitConfirm_EscDrillOut(t *testing.T) {
	m := newLiveModel()
	// Drill into loop to leave top level
	loop := &StepNode{ID: "tasks", Type: NodeLoop, Status: StatusInProgress, Parent: m.tree.Root}
	m.tree.Root.Children = append(m.tree.Root.Children, loop)
	m.path = append(m.path, loop)

	// Esc while drilled in should drill out, not confirm
	m2, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = m2.(*Model)
	if m.quitConfirming {
		t.Error("Esc while drilled in should drill out, not open quit confirm")
	}
	if len(m.path) != 1 {
		t.Errorf("path len = %d, want 1 after drill-out", len(m.path))
	}
}

func TestModel_LiveRun_QuitConfirm_Decline(t *testing.T) {
	m := newLiveModel()
	m.quitConfirming = true

	m2, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	m = m2.(*Model)
	if m.quitConfirming {
		t.Error("expected quitConfirming=false after n")
	}
	if !m.running {
		t.Error("expected running=true after declining quit")
	}
}

func TestModel_LiveRun_QuitConfirm_AcceptMarksExitRequested(t *testing.T) {
	m := newLiveModel()
	m.quitConfirming = true

	m2, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	m = m2.(*Model)
	if cmd == nil {
		t.Fatal("expected accepted quit confirmation to quit")
	}
	if !m.ExitRequested() {
		t.Fatal("accepted quit confirmation should mark exit requested")
	}
}

func TestModel_LiveRun_CtrlCCancelsQuitConfirmationDuringTerminalHandoff(t *testing.T) {
	m := newLiveModel()
	m.Update(liverun.SuspendedMsg{})
	m.quitConfirming = true

	m2, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = m2.(*Model)
	if cmd != nil {
		t.Fatalf("Ctrl+C command = %T, want nil while a live run is active", cmd)
	}
	if m.ExitRequested() {
		t.Fatal("Ctrl+C should not mark exit requested while a live run is active")
	}
	if m.quitConfirming {
		t.Fatal("Ctrl+C should dismiss the quit confirmation")
	}
}

func TestModel_CtrlCExitsFromLegendAfterRun(t *testing.T) {
	m := newLiveModel()
	m.running = false
	m.showLegend = true

	m2, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = m2.(*Model)
	if cmd == nil {
		t.Fatal("Ctrl+C should quit while legend is open")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected Ctrl+C command to quit, got %T", cmd())
	}
	if !m.ExitRequested() {
		t.Fatal("Ctrl+C should mark exit requested while legend is open")
	}
}

func TestModel_LiveRun_QuitAfterDone_NoConfirm(t *testing.T) {
	m := newLiveModel()
	m.running = false
	m.liveResult = "success"

	// q after done should exit immediately (emit ExitMsg) without confirmation
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if m.quitConfirming {
		t.Error("quitConfirming should not be set after run is done")
	}
	if cmd == nil {
		t.Error("expected an exit command after q on completed run")
	}
	if !m.ExitRequested() {
		t.Error("q after done should mark exit requested")
	}
}

func containsString(s, substr string) bool {
	return strings.Contains(s, substr)
}

func generateLargeOutput(lines int) string {
	var b []byte
	for i := 0; i < lines; i++ {
		b = append(b, "output line content here\n"...)
	}
	return string(b)
}

// ---- live follow / navigateToNode / lockout tests ----

func newLiveModelWithFlags() *Model {
	tree := liveTree()
	return &Model{
		tree:         tree,
		entered:      FromLiveRun,
		path:         []*StepNode{tree.Root},
		loadedFull:   make(map[string]bool),
		termWidth:    120,
		termHeight:   40,
		running:      true,
		followActive: true,
		followTail:   true,
		altScreen:    true,
	}
}

func TestModel_FromLiveRun_DefaultFlags(t *testing.T) {
	sessionDir := t.TempDir()
	// Write a minimal workflow file so the loader can build a tree.
	wfPath := sessionDir + "/workflow.yaml"
	wfContent := "name: live-workflow\nsteps:\n  - id: build\n    command: make\n"
	if err := os.WriteFile(wfPath, []byte(wfContent), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}

	m, err := New(sessionDir, "", FromLiveRun)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !m.followActive || !m.followTail {
		t.Errorf("live follow flags = active:%v tail:%v, want both true", m.followActive, m.followTail)
	}
	if !m.running {
		t.Error("running should be true in FromLiveRun")
	}
}

func TestModel_FromList_DefaultFlags(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	if m.followActive || m.followTail {
		t.Errorf("historical follow flags = active:%v tail:%v, want both false", m.followActive, m.followTail)
	}
}

func TestModel_NewRewoundStateFocusesPersistedCurrentStep(t *testing.T) {
	dir := t.TempDir()
	topPath := filepath.Join(dir, "onboarding-v1.0.yaml")
	guidedPath := filepath.Join(dir, "guided-workflow-v1.0.yaml")
	validatorPath := filepath.Join(dir, "validator-v1.0.yaml")
	writeFile(t, topPath, `name: onboarding
steps:
  - id: step-types-demo
    command: echo demo
  - id: guided-workflow
    workflow: guided-workflow-v1.0.yaml
  - id: validator
    workflow: validator-v1.0.yaml
  - id: advanced
    command: echo advanced
`)
	writeFile(t, guidedPath, `name: guided-workflow
steps:
  - id: implement
    command: echo implement
  - id: summary
    mode: ui
    title: Summary
    body: Done
    actions:
      - label: Continue
        outcome: continue
`)
	writeFile(t, validatorPath, `name: validator
steps:
  - id: review-validator-status
    mode: ui
    title: Validator
    body: Review
    actions:
      - label: Continue
        outcome: continue
`)

	sessionDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir session: %v", err)
	}
	state := model.RunState{
		WorkflowFile: topPath,
		WorkflowName: "onboarding",
		WorkflowHash: "hash-1",
		CurrentStep: model.CurrentStep{Nested: &model.NestedStepState{
			StepID:            "guided-workflow",
			SessionIDs:        map[string]string{},
			CapturedVariables: map[string]model.CapturedValue{},
			Child: &model.NestedStepState{
				StepID:            "summary",
				SessionIDs:        map[string]string{},
				CapturedVariables: map[string]model.CapturedValue{},
			},
		}},
		Params: map[string]string{},
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	writeFile(t, filepath.Join(sessionDir, "state.json"), string(data))
	writeFile(t, filepath.Join(sessionDir, "audit.log"), strings.Join([]string{
		`2026-05-17T00:00:00Z run_start {"workflow_hash":"hash-1"}`,
		`2026-05-17T00:00:01Z [step-types-demo] step_start {}`,
		`2026-05-17T00:00:02Z [step-types-demo] step_end {"outcome":"success"}`,
		`2026-05-17T00:00:03Z [guided-workflow] step_start {}`,
		`2026-05-17T00:00:04Z [guided-workflow, sub:guided-workflow, implement] step_start {}`,
		`2026-05-17T00:00:05Z [guided-workflow, sub:guided-workflow, implement] step_end {"outcome":"success"}`,
		`2026-05-17T00:00:06Z [guided-workflow, sub:guided-workflow, summary] step_start {}`,
		`2026-05-17T00:00:07Z [guided-workflow, sub:guided-workflow, summary] step_end {"outcome":"success"}`,
		`2026-05-17T00:00:08Z [guided-workflow] sub_workflow_end {"outcome":"success"}`,
		`2026-05-17T00:00:09Z [validator] step_start {}`,
		`2026-05-17T00:00:10Z [validator, sub:validator, review-validator-status] step_start {}`,
		"",
	}, "\n"))

	m, err := New(sessionDir, "", FromLiveRun)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	selected := m.selectedNode()
	if selected == nil || selected.ID != "summary" {
		t.Fatalf("selected node = %#v, want active leaf summary", selected)
	}
	guided := childByID(m.tree.Root, "guided-workflow")
	if guided.Status != StatusInProgress {
		t.Fatalf("guided-workflow status = %v, want in-progress", guided.Status)
	}
	if !guided.SubLoaded {
		t.Fatal("guided-workflow should be loaded so its current child can be shown")
	}
	summary := childByID(guided, "summary")
	if summary == nil || summary.Status != StatusInProgress {
		t.Fatalf("summary = %#v, want in-progress", summary)
	}
	validator := childByID(m.tree.Root, "validator")
	if validator.Status != StatusPending {
		t.Fatalf("validator status = %v, want pending after state rewind", validator.Status)
	}
}

func TestModel_NavigateToNode_TopLevel(t *testing.T) {
	tree := simpleTree()
	m := newTestModel(tree, FromList)

	// Navigate to the third child (loop, index 2)
	target := tree.Root.Children[2]
	m.navigateToNode(target)

	if len(m.path) != 1 {
		t.Fatalf("path len = %d, want 1 for top-level node", len(m.path))
	}
	if m.cursor != 2 {
		t.Fatalf("cursor = %d, want 2", m.cursor)
	}
}

func TestModel_NavigateToNode_InsideIteration(t *testing.T) {
	tree := simpleTree()
	m := newTestModel(tree, FromList)

	// iter1 (index 0 in loop.Children) has one child: iter1child
	loop := tree.Root.Children[2] // NodeLoop
	iter1 := loop.Children[0]     // NodeIteration (index 0)
	target := iter1.Children[0]   // "run-task" shell step

	m.navigateToNode(target)

	if len(m.path) != 1 || m.selectedNode() != target {
		t.Fatalf("navigate should preserve root scope and select nested node: path=%d selected=%v", len(m.path), m.selectedNode())
	}
}

func TestModel_NavigateToNode_AutoFlatten(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	loop := &StepNode{ID: "my-loop", Type: NodeLoop, Status: StatusInProgress, Parent: root, AutoFlatten: true}
	subwf := &StepNode{
		ID: "impl", Type: NodeSubWorkflow, Status: StatusInProgress,
		StaticWorkflowPath: "/repo/workflows/impl.yaml", SubLoaded: true,
	}
	subChild := &StepNode{ID: "step-a", Type: NodeShell, Status: StatusPending, Parent: subwf}
	subwf.Children = []*StepNode{subChild}
	iter := &StepNode{
		ID: "my-loop", Type: NodeIteration, Status: StatusInProgress, Parent: loop,
		IterationIndex: 0, FlattenTarget: subwf, Children: []*StepNode{subwf},
	}
	subwf.Parent = iter
	loop.Children = []*StepNode{iter}
	root.Children = []*StepNode{loop}
	tree := &Tree{Root: root}
	m := newTestModel(tree, FromList)

	// Navigate to subChild (inside auto-flattened iter)
	m.navigateToNode(subChild)

	if len(m.path) != 1 || m.selectedNode() != subChild {
		t.Fatalf("navigate should preserve root scope and select auto-flattened child: path=%d selected=%v", len(m.path), m.selectedNode())
	}
}

func TestModel_StepStateMsg_AutoFollow_NavigatesCursor(t *testing.T) {
	tree := simpleTree()
	m := newLiveModelWithFlags()
	m.tree = tree
	m.path = []*StepNode{tree.Root}

	// Simulate StepStateMsg for the second child (agent, index 1, ID "implement")
	m.Update(liverun.StepStateMsg{ActiveStepPrefix: "[implement]"})

	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1 after auto-follow StepStateMsg", m.cursor)
	}
	if m.activeStepPrefix != "[implement]" {
		t.Fatalf("activeStepPrefix = %q, want [implement]", m.activeStepPrefix)
	}
}

// TestModel_StepStateMsg_AutoFollow_NoDrillIn verifies that when the active step
// is nested inside a loop iteration, auto-follow moves the cursor to the
// top-level ancestor (the loop) but does NOT drill into the loop.
func TestModel_StepStateMsg_AutoFollow_NoDrillIn(t *testing.T) {
	tree := simpleTree()
	m := newLiveModelWithFlags()
	m.tree = tree
	m.path = []*StepNode{tree.Root}
	m.cursor = 0

	// The prefix [tasks:0, run-task] refers to run-task inside iter1 inside tasks loop.
	m.Update(liverun.StepStateMsg{ActiveStepPrefix: "[tasks:0, run-task]"})

	if got := m.selectedNode(); got == nil || got.ID != "run-task" {
		t.Fatalf("selected = %#v, want active nested run-task leaf", got)
	}
	// path must remain at root — no drill-in
	if len(m.path) != 1 {
		t.Fatalf("path len = %d, want 1 (no drill-in)", len(m.path))
	}
}

func TestModel_StepStateMsg_ActiveRunAutoScrollsLog(t *testing.T) {
	tree := simpleTree()
	m := newLiveModelWithFlags()
	m.tree = tree
	m.path = []*StepNode{tree.Root}
	m.detailOffset = 7

	m.Update(liverun.StepStateMsg{ActiveStepPrefix: "[implement]"})

	// After the fix, detailOffset is clamped to [0, maxOffset] immediately after
	// rebuild, so it should be well below the MaxInt32 sentinel value.
	if m.detailOffset == 7 {
		t.Fatal("detailOffset should have changed (auto-scroll should fire)")
	}
	if m.detailOffset > 10_000 {
		t.Fatalf("detailOffset too large (%d); auto-scroll should clamp to real maxOffset", m.detailOffset)
	}
}

func TestModel_OutputChunk_AutoFollowTailsActiveStep(t *testing.T) {
	m := newLiveModelWithFlags()
	m.termHeight = 15
	m.activeStepPrefix = "[build]"
	m.cursor = 0

	m.Update(liverun.OutputChunkMsg{
		StepPrefix: "[build]",
		Stream:     "stdout",
		Bytes:      []byte(generateLargeOutput(80)),
	})

	want := m.maxDetailOffset()
	if m.detailOffset != want {
		t.Fatalf("detailOffset = %d, want selected detail tail offset %d", m.detailOffset, want)
	}
	if m.detailOffset == 0 {
		t.Fatal("auto-follow pinned selected detail at its header instead of tailing output")
	}
}

func TestModel_StepStateMsg_AutoFollowScrollsDetailToActiveSelection(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	runValidator := &StepNode{
		ID:                  "run-validator",
		Type:                NodeSubWorkflow,
		Status:              StatusInProgress,
		Parent:              root,
		StaticWorkflow:      "run-validator-v1.0.yaml",
		StaticWorkflowPath:  "/fixtures/workflows/core/run-validator-v1.0.yaml",
		InterpolatedCommand: "agent-validator run --report",
	}
	review := &StepNode{
		ID:                 "review-validator-status",
		Type:               NodeInteractiveAgent,
		Status:             StatusInProgress,
		Parent:             root,
		StaticAgent:        "planner",
		AgentCLI:           "claude",
		SessionID:          "review-session",
		InterpolatedPrompt: strings.Repeat("review prompt line\n", 40),
	}
	root.Children = []*StepNode{runValidator, review}

	m := newLiveModelWithFlags()
	m.tree = &Tree{Root: root}
	m.path = []*StepNode{root}
	m.termHeight = 15
	m.cursor = 1
	m.detailOffset = 0

	m.Update(liverun.StepStateMsg{ActiveStepPrefix: "[run-validator]"})

	if selected := m.selectedNode(); selected != runValidator {
		t.Fatalf("selected node = %#v, want run-validator", selected)
	}
	if m.detailLineCount == 0 {
		t.Fatal("selected detail should have measured content")
	}
}

func TestModel_StepStateMsg_AutoFollowOff_NoNavigation(t *testing.T) {
	tree := simpleTree()
	m := newLiveModelWithFlags()
	m.tree = tree
	m.path = []*StepNode{tree.Root}
	m.cursor = 0
	m.followActive = false

	m.Update(liverun.StepStateMsg{ActiveStepPrefix: "[implement]"})

	// cursor should stay at 0 since active follow is off
	if m.cursor != 0 {
		t.Fatalf("cursor = %d, want 0 when active follow is disabled", m.cursor)
	}
}

func TestModel_StepStateMsgDoesNotMovePausedSelectedViewport(t *testing.T) {
	m := newLiveModelWithFlags()
	m.termHeight = 10
	selected := m.tree.Root.Children[0]
	selected.Stdout = generateLargeOutput(80)
	m.followActive = false
	m.followTail = true
	m.rebuildDetail()
	m.detailOffset = 0

	m.Update(liverun.StepStateMsg{ActiveStepPrefix: "[implement]"})

	if m.selectedNode() != selected {
		t.Fatalf("paused selection changed to %v, want %v", m.selectedNode(), selected)
	}
	if m.detailOffset != 0 {
		t.Fatalf("later execution moved paused viewport to %d, want 0", m.detailOffset)
	}
}

func TestModel_RefreshDoesNotMovePausedSelectedViewportWithoutNewOutput(t *testing.T) {
	m := newLiveModelWithFlags()
	m.termHeight = 10
	m.tree.Root.Children[0].Stdout = generateLargeOutput(80)
	m.followActive = false
	m.followTail = true
	m.rebuildDetail()
	m.detailOffset = 0

	m.Update(tuistyle.RefreshMsg{})

	if m.detailOffset != 0 {
		t.Fatalf("refresh moved paused viewport to %d, want 0", m.detailOffset)
	}
}

func TestModel_ManualNavigationPausesOnlyActiveFollow(t *testing.T) {
	m := newLiveModelWithFlags()

	// Tree navigation pauses active follow. Scrolling upward pauses both modes,
	// while scrolling downward leaves both engaged.
	for _, key := range []tea.Msg{
		tea.KeyMsg{Type: tea.KeyUp},
		tea.KeyMsg{Type: tea.KeyDown},
	} {
		m.followActive = true
		m.followTail = true
		m.Update(key)
		if m.followActive {
			t.Errorf("key %v should clear active follow", key)
		}
		if !m.followTail {
			t.Errorf("key %v should preserve tail follow", key)
		}
	}
	m.followActive = true
	m.followTail = true
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	if !m.followActive || !m.followTail {
		t.Fatalf("j follow flags = active:%v tail:%v, want both true", m.followActive, m.followTail)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})
	if m.followActive || m.followTail {
		t.Fatalf("k follow flags = active:%v tail:%v, want both false", m.followActive, m.followTail)
	}
}

func TestModel_SummaryNavigationPausesActiveFollow(t *testing.T) {
	m := newLiveModelWithFlags()
	m.showSummary = true
	m.followActive = true
	m.followTail = true

	m.Update(tea.KeyMsg{Type: tea.KeyDown})

	if m.followActive {
		t.Fatal("summary navigation should pause active follow")
	}
	if !m.followTail {
		t.Fatal("summary navigation should preserve tail follow")
	}
}

func TestModel_ArrowToPendingStepRebuildsSelectedDetailAtTop(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	done := &StepNode{
		ID:            "setup",
		Type:          NodeShell,
		Status:        StatusSuccess,
		Parent:        root,
		StaticCommand: "echo setup",
		ExitCode:      intPtr(0),
	}
	pending := &StepNode{
		ID:            "deploy",
		Type:          NodeShell,
		Status:        StatusPending,
		Parent:        root,
		StaticCommand: "echo deploy",
	}
	root.Children = []*StepNode{done, pending}

	m := newTestModel(&Tree{Root: root}, FromList)
	m.rebuildDetail()

	m.Update(tea.KeyMsg{Type: tea.KeyDown})

	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1", m.cursor)
	}
	if m.detailLineCount == 0 {
		t.Fatal("pending selected detail was not rebuilt")
	}
	if m.detailOffset != 0 {
		t.Fatalf("detailOffset = %d, want selected detail top", m.detailOffset)
	}
}

func TestModel_EnterEsc_ClearAutoFollow(t *testing.T) {
	m := newLiveModelWithFlags()
	// Add a loop to drill into to avoid the quit-confirm path on Esc at top level
	loop := &StepNode{ID: "tasks", Type: NodeLoop, Parent: m.tree.Root}
	m.tree.Root.Children = append(m.tree.Root.Children, loop)
	m.cursor = len(m.tree.Root.Children) - 1 // select loop

	// Enter should clear active follow.
	m.followActive = true
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.followActive {
		t.Error("Enter should clear active follow")
	}

	// Esc should clear active follow.
	m.followActive = true
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.followActive {
		t.Error("Esc should clear active follow")
	}
}

func TestModel_LKey_ReengagesAutoFollow(t *testing.T) {
	tree := simpleTree()
	m := newLiveModelWithFlags()
	m.tree = tree
	m.path = []*StepNode{tree.Root}
	m.followActive = false
	m.activeStepPrefix = "[implement]" // agent step at index 1

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})

	if !m.followActive || !m.followTail {
		t.Errorf("l follow flags = active:%v tail:%v, want both true", m.followActive, m.followTail)
	}
	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1 after l key", m.cursor)
	}
}

func TestModel_LKey_ReengagesAutoFollowAtActiveTail(t *testing.T) {
	m := newLiveModelWithFlags()
	m.termHeight = 15
	m.followActive = false
	m.followTail = false
	m.activeStepPrefix = "[build]"
	m.tree.Root.Children[0].Stdout = generateLargeOutput(80)
	m.rebuildDetail()
	m.detailOffset = 0

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})

	want := m.maxDetailOffset()
	if m.detailOffset != want {
		t.Fatalf("detailOffset = %d, want active tail offset %d", m.detailOffset, want)
	}
}

// TestModel_LKey_NoDrillIn verifies that pressing l re-engages active follow
// at the current drill level without drilling into sub-workflows or loops.
func TestModel_LKey_NoDrillIn(t *testing.T) {
	tree := simpleTree()
	m := newLiveModelWithFlags()
	m.tree = tree
	m.path = []*StepNode{tree.Root}
	m.followActive = false
	// Active step is nested inside the tasks loop iteration
	m.activeStepPrefix = "[tasks:0, run-task]"

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})

	if !m.followActive || !m.followTail {
		t.Errorf("l follow flags = active:%v tail:%v, want both true", m.followActive, m.followTail)
	}
	if got := m.selectedNode(); got == nil || got.ID != "run-task" {
		t.Fatalf("selected = %#v, want active nested run-task leaf", got)
	}
	if len(m.path) != 1 {
		t.Fatalf("path len = %d, want 1 (no drill-in)", len(m.path))
	}
}

func TestModel_MouseWheelUpPausesBothFollowModes(t *testing.T) {
	m := newLiveModelWithFlags()
	m.followActive = true
	m.followTail = true

	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})

	if m.followActive || m.followTail {
		t.Errorf("mouse wheel up follow flags = active:%v tail:%v, want both false", m.followActive, m.followTail)
	}
}

func TestModel_MouseWheelDownPreservesFollowModes(t *testing.T) {
	m := newLiveModelWithFlags()
	m.followActive = true
	m.followTail = true

	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown})

	if !m.followActive || !m.followTail {
		t.Errorf("mouse wheel down follow flags = active:%v tail:%v, want both true", m.followActive, m.followTail)
	}
}

func TestModel_MouseWheelDown_ChangesLogOffset(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.detailLineCount = 100
	initial := m.detailOffset

	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	if m.detailOffset <= initial {
		t.Fatalf("mouse wheel down should increase detailOffset: got %d, want > %d", m.detailOffset, initial)
	}
}

func TestModel_MouseWheelUp_ChangesLogOffset(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	m.detailLineCount = 100
	m.detailOffset = 10

	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	if m.detailOffset >= 10 {
		t.Fatalf("mouse wheel up should decrease detailOffset: got %d, want < 10", m.detailOffset)
	}
}

func TestModel_LiveRun_OutputChunk_DoesNotTailWhenTailFollowOff(t *testing.T) {
	m := newLiveModelWithFlags()
	m.termHeight = 10
	shell := m.tree.Root.Children[0]
	shell.Stdout = generateLargeOutput(100)
	lineCount := m.rebuildDetail()
	m.clampDetailOffset(lineCount)
	m.detailOffset = m.maxDetailOffset()

	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	if m.followTail {
		t.Fatal("test setup: mouse wheel up should clear tail follow")
	}
	scrolledOffset := m.detailOffset

	m.Update(liverun.OutputChunkMsg{StepPrefix: "[build]", Stream: "stdout", Bytes: []byte("new output\n")})

	if m.detailOffset != scrolledOffset {
		t.Fatalf("output chunk should not tail when tail follow is off: before=%d after=%d", scrolledOffset, m.detailOffset)
	}
}

func TestModel_TKeyFollowsOnlySelectedExecution(t *testing.T) {
	m := newLiveModelWithFlags()
	m.termHeight = 10
	selected := m.tree.Root.Children[0]
	selected.Stdout = generateLargeOutput(80)
	m.activeStepPrefix = "[implement]"
	m.followActive = false
	m.followTail = false
	m.rebuildDetail()
	m.detailOffset = 0

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})

	if m.selectedNode() != selected {
		t.Fatalf("t changed selection to %v, want selected execution %v", m.selectedNode(), selected)
	}
	if m.followActive {
		t.Fatal("t re-engaged active follow")
	}
	if !m.followTail {
		t.Fatal("t did not engage tail follow")
	}
	if m.detailOffset != m.maxDetailOffset() {
		t.Fatalf("t offset = %d, want selected tail %d", m.detailOffset, m.maxDetailOffset())
	}

	m.Update(liverun.OutputChunkMsg{StepPrefix: "[build]", Stream: "stdout", Bytes: []byte("later selected output\n")})
	if m.detailOffset != m.maxDetailOffset() {
		t.Fatalf("selected later output did not stay tailed: offset=%d tail=%d", m.detailOffset, m.maxDetailOffset())
	}
}

func TestModel_ResumedMsg_ReEnablesMouse(t *testing.T) {
	m := newLiveModelWithFlags()
	_, cmd := m.Update(liverun.ResumedMsg{})
	if cmd == nil {
		t.Fatal("ResumedMsg should return a command to re-enable mouse")
	}
	msg := cmd()
	if _, ok := msg.(tea.MouseMsg); ok {
		t.Fatal("expected enableMouseCellMotionMsg, not MouseMsg")
	}
	got := fmt.Sprintf("%T", msg)
	if got != "tea.enableMouseCellMotionMsg" {
		t.Fatalf("ResumedMsg should return EnableMouseCellMotion cmd, got %s", got)
	}
}

func TestModel_SuspendedMsg_StopsHiddenPulseRendering(t *testing.T) {
	m := newLiveModelWithFlags()
	m.pulsePhase = 1.25

	m.Update(liverun.SuspendedMsg{})

	if got := m.View(); got != "" {
		t.Fatalf("View() while suspended = %q, want empty output", got)
	}
	_, cmd := m.Update(tuistyle.PulseMsg{})
	if cmd != nil {
		t.Fatal("suspended run view should stop the pulse chain")
	}
	if m.pulsePhase != 1.25 {
		t.Fatalf("pulsePhase = %v, want 1.25", m.pulsePhase)
	}
}

func TestModel_SuspendedMsg_StopsHiddenRefresh(t *testing.T) {
	m := newLiveModelWithFlags()
	m.Update(liverun.SuspendedMsg{})

	_, cmd := m.Update(tuistyle.RefreshMsg{})

	if cmd != nil {
		t.Fatal("suspended run view should stop the refresh chain")
	}
}

func TestModel_ResumedMsg_RestartsStoppedPulseChain(t *testing.T) {
	m := newLiveModelWithFlags()
	m.Update(liverun.SuspendedMsg{})
	m.Update(tuistyle.PulseMsg{})

	_, cmd := m.Update(liverun.ResumedMsg{})
	if cmd == nil {
		t.Fatal("ResumedMsg should restart a pulse chain stopped during suspension")
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("ResumedMsg command = %T, want tea.BatchMsg", msg)
	}
	if len(batch) != 2 {
		t.Fatalf("ResumedMsg batch has %d commands, want mouse enable and pulse", len(batch))
	}
}

func TestModel_ResumedMsg_RestartsStoppedRefreshChain(t *testing.T) {
	m := newLiveModelWithFlags()
	m.Update(liverun.SuspendedMsg{})
	m.Update(tuistyle.RefreshMsg{})

	_, cmd := m.Update(liverun.ResumedMsg{})
	if cmd == nil {
		t.Fatal("ResumedMsg should restart a refresh chain stopped during suspension")
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("ResumedMsg command = %T, want tea.BatchMsg", msg)
	}
	if len(batch) != 2 {
		t.Fatalf("ResumedMsg batch has %d commands, want mouse enable and refresh", len(batch))
	}
}

func TestModel_ResumedMsgRefreshesCallsWithoutReengagingPausedFollow(t *testing.T) {
	tree := agentCallTestTree()
	parent := tree.Root.Children[0]
	parent.Status = StatusInProgress
	m := newTestModel(tree, FromLiveRun)
	m.sessionDir = t.TempDir()
	m.running = true
	m.followActive = false
	m.followTail = false
	m.setSelected(parent)
	appendAuditTestEvent(t, m.sessionDir, agentCallStartEvent("call-1", "attempt-1", "agent", "implementor"))

	m.Update(liverun.ResumedMsg{})

	if len(parent.Children) != 1 {
		t.Fatalf("recorded call was not reconstructed: %#v", parent.Children)
	}
	if m.selectedNode() != parent {
		t.Fatalf("paused selection changed to %v, want parent", m.selectedNode())
	}
	if m.followActive || m.followTail {
		t.Fatalf("resumed follow flags = active:%v tail:%v, want both false", m.followActive, m.followTail)
	}
}

func TestModel_ExecDone_Failed_JumpsToFailedStep(t *testing.T) {
	tree := simpleTree()
	// Mark the first step (shell "build") as failed
	tree.Root.Children[0].Status = StatusFailed

	m := newLiveModelWithFlags()
	m.tree = tree
	m.path = []*StepNode{tree.Root}
	m.cursor = 3 // start somewhere else

	m.Update(liverun.ExecDoneMsg{Result: "failed"})

	// Cursor should jump to the failed step (index 0, "build")
	if m.cursor != 0 {
		t.Fatalf("cursor = %d, want 0 (index of failed step)", m.cursor)
	}
}

func TestModel_ExecDone_Failed_NoFailedStep_NoChange(t *testing.T) {
	m := newLiveModelWithFlags()
	m.cursor = 0

	// No step has StatusFailed — navigateToNode should be a no-op
	m.Update(liverun.ExecDoneMsg{Result: "failed"})

	if m.cursor != 0 {
		t.Fatalf("cursor changed to %d, want 0 (no failed step)", m.cursor)
	}
}

func TestModel_ExecDone_SuccessStaysOpenOnFinalStep(t *testing.T) {
	tree := simpleTree()
	for _, c := range tree.Root.Children {
		c.Status = StatusSuccess
	}

	m := newLiveModelWithFlags()
	m.tree = tree
	m.path = []*StepNode{tree.Root}
	m.cursor = 1 // somewhere other than the last child
	m.sessionDir = t.TempDir()
	if err := runlock.Write(m.sessionDir); err != nil {
		t.Fatalf("write run lock: %v", err)
	}
	m.active = true

	m.Update(liverun.ExecDoneMsg{Result: "success"})

	if m.showSummary {
		t.Fatal("successful live completion should keep the detailed view")
	}
	if len(m.path) != 1 || m.path[0] != tree.Root {
		t.Fatalf("path should remain at root, got %d segments", len(m.path))
	}
	if got, want := m.selectedNode(), tree.Root.Children[len(tree.Root.Children)-1]; got != want {
		t.Fatalf("selected node = %v, want final top-level step %v", got, want)
	}
	if m.followActive || m.followTail {
		t.Errorf("terminal follow flags = active:%v tail:%v, want both false", m.followActive, m.followTail)
	}
	if m.active || m.running {
		t.Errorf("terminal live state = active:%v running:%v, want both false", m.active, m.running)
	}
}

func TestModel_HelpBar_ShowsLiveHint_WhenActiveFollowOff(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true
	m.followActive = false

	help := m.renderHelpBar()
	if !containsString(help, "l follow") {
		t.Errorf("help bar missing 'l follow' hint: %q", help)
	}
}

func TestModel_HelpBar_HidesLiveHint_WhenActiveFollowOn(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true
	m.followActive = true

	help := m.renderHelpBar()
	if containsString(help, "l follow") {
		t.Errorf("help bar should not show 'l follow' when active follow is on: %q", help)
	}
}

func TestModel_Legend_ContainsLiveNavKeys(t *testing.T) {
	m := newLiveModelWithFlags()
	m.showLegend = true

	legend := m.View()
	for _, want := range []string{"l", "Live Navigation"} {
		if !containsString(legend, want) {
			t.Errorf("legend missing %q", want)
		}
	}
	for _, want := range []string{"t  follow selected response", "l  jump to active step"} {
		if !containsString(legend, want) {
			t.Errorf("legend missing %q:\n%s", want, legend)
		}
	}
}

func TestModel_HelpBar_Live_HidesEscBackAndEnterResume(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true

	help := m.renderHelpBar()
	if containsString(help, "esc back") {
		t.Errorf("help bar should hide 'esc back' while running: %q", help)
	}
	if containsString(help, "enter resume") {
		t.Errorf("help bar should hide 'enter resume' while running: %q", help)
	}
}

func TestModel_HelpBar_Live_ShowsEscBackAndEnterResume_AfterExecDone(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true

	// Replace the default single-shell tree with one containing a completed
	// agent step so renderHelpBar has a resume-able selection to advertise.
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	agent := &StepNode{
		ID:        "implement",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    root,
		AgentCLI:  "claude",
		SessionID: "sess-1",
	}
	root.Children = []*StepNode{agent}
	m.tree = &Tree{Root: root}
	m.path = []*StepNode{root}
	m.cursor = 0

	m.Update(liverun.ExecDoneMsg{Result: "success"})

	help := m.renderHelpBar()
	if !containsString(help, "esc back") {
		t.Errorf("help bar should show 'esc back' after run completes: %q", help)
	}
	if !containsString(help, "enter resume") {
		t.Errorf("help bar should show 'enter resume' after run completes: %q", help)
	}
}

func TestModel_LiveRun_ResumeMsg_StoresInfoAndQuits(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = false

	_, cmd := m.Update(ResumeMsg{AgentCLI: "claude", SessionID: "sess-xyz"})
	if cmd == nil {
		t.Fatal("ResumeMsg should produce a cmd that quits the program")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("expected tea.QuitMsg, got %T", cmd())
	}
	if m.ResumeAgentCLI() != "claude" || m.ResumeSessionID() != "sess-xyz" {
		t.Fatalf("resume info not stored: cli=%q, session=%q", m.ResumeAgentCLI(), m.ResumeSessionID())
	}
}

// ---- NewForReentry tests ----

func TestNewForReentry_HasCorrectState(t *testing.T) {
	sessionDir := t.TempDir()
	m, err := NewForReentry(sessionDir, "", FromLiveRun, nil)
	if err != nil {
		t.Fatalf("NewForReentry: %v", err)
	}
	if m.running {
		t.Error("running should be false in NewForReentry model")
	}
	if m.followActive || m.followTail {
		t.Errorf("reentry follow flags = active:%v tail:%v, want both false", m.followActive, m.followTail)
	}
	if m.entered != FromLiveRun {
		t.Errorf("entered = %d, want FromLiveRun (%d)", m.entered, FromLiveRun)
	}
}

func TestNewForReentry_PreservesProvidedEntered(t *testing.T) {
	for _, entered := range []Entered{FromList, FromInspect, FromLiveRun} {
		sessionDir := t.TempDir()
		m, err := NewForReentry(sessionDir, "", entered, nil)
		if err != nil {
			t.Fatalf("NewForReentry(%d): %v", entered, err)
		}
		if m.entered != entered {
			t.Errorf("entered = %d, want %d", m.entered, entered)
		}
		if m.Entered() != entered {
			t.Errorf("Entered() = %d, want %d", m.Entered(), entered)
		}
		if m.SessionDir() != sessionDir {
			t.Errorf("SessionDir() = %q, want %q", m.SessionDir(), sessionDir)
		}
	}
}

func TestNewForReentry_SpawnError_ShowsInView(t *testing.T) {
	sessionDir := t.TempDir()
	m, err := NewForReentry(sessionDir, "", FromLiveRun, errors.New("spawn failed: claude: not found in PATH"))
	if err != nil {
		t.Fatalf("NewForReentry: %v", err)
	}
	m.termWidth = 120
	m.termHeight = 40
	v := m.View()
	if !containsString(v, "not found") {
		t.Errorf("view should surface spawn error; got: %q", v)
	}
}

func TestNewForReentry_NoSpawnError_NoNotice(t *testing.T) {
	sessionDir := t.TempDir()
	m, err := NewForReentry(sessionDir, "", FromLiveRun, nil)
	if err != nil {
		t.Fatalf("NewForReentry: %v", err)
	}
	if m.notice != "" {
		t.Errorf("notice should be empty when no spawn error; got %q", m.notice)
	}
}

func TestNewForReentry_Enter_AgentStep_EmitsResumeMsg(t *testing.T) {
	sessionDir := t.TempDir()
	m, err := NewForReentry(sessionDir, "", FromLiveRun, nil)
	if err != nil {
		t.Fatalf("NewForReentry: %v", err)
	}
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusSuccess}
	agent := &StepNode{
		ID:        "implement",
		Type:      NodeHeadlessAgent,
		Status:    StatusSuccess,
		Parent:    root,
		AgentCLI:  "claude",
		SessionID: "sess-reentry",
	}
	root.Children = []*StepNode{agent}
	m.tree = &Tree{Root: root}
	m.path = []*StepNode{root}
	m.cursor = 0

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter on agent step should produce a cmd")
	}
	msg := cmd()
	resume, ok := msg.(ResumeMsg)
	if !ok {
		t.Fatalf("expected ResumeMsg, got %T", msg)
	}
	if resume.SessionID != "sess-reentry" {
		t.Fatalf("session ID = %q, want %q", resume.SessionID, "sess-reentry")
	}
}

// TestModel_StatusGlyph_BlinkOffHidesDot verifies that the in-progress
// indicator on an active step disappears during the off-half of the blink
// cycle — rather than being recolored.
func TestModel_StatusGlyph_BlinkOffHidesDot(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true

	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	step := &StepNode{
		ID:     "running-step",
		Type:   NodeShell,
		Status: StatusInProgress,
		Parent: root,
	}
	root.Children = []*StepNode{step}
	m.tree = &Tree{Root: root}
	m.path = []*StepNode{root}

	// On-phase (sin(0) = 0, which BlinkOn treats as on): a "●" must be present.
	m.pulsePhase = 0
	if on := m.statusGlyph(step); !strings.Contains(on, "●") {
		t.Errorf("on-phase glyph should render '●', got %q", on)
	}
	// Off-phase (sin(3π/2) = -1): the "●" must NOT appear — rendered invisible.
	m.pulsePhase = 1.5 * math.Pi
	off := m.statusGlyph(step)
	if strings.Contains(off, "●") {
		t.Errorf("off-phase glyph should hide '●', got %q", off)
	}
	// Width must still be preserved so the step-list columns don't jump.
	if lipgloss.Width(off) != lipgloss.Width("●") {
		t.Errorf("off-phase width = %d, want %d (preserve column alignment)",
			lipgloss.Width(off), lipgloss.Width("●"))
	}
}

func TestModel_StatusGlyph_UIInProgressDoesNotBlink(t *testing.T) {
	m := newLiveModelWithFlags()
	m.running = true

	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	step := &StepNode{
		ID:     "pick-scope",
		Type:   NodeUI,
		Status: StatusInProgress,
		Parent: root,
	}
	root.Children = []*StepNode{step}
	m.tree = &Tree{Root: root}
	m.path = []*StepNode{root}

	m.pulsePhase = 0
	on := m.statusGlyph(step)
	m.pulsePhase = 1.5 * math.Pi
	off := m.statusGlyph(step)

	if !strings.Contains(on, "●") || !strings.Contains(off, "●") {
		t.Fatalf("ui in-progress glyph should stay visible, got on=%q off=%q", on, off)
	}
	if on != off {
		t.Fatalf("ui in-progress glyph should not blink, got on=%q off=%q", on, off)
	}
}

func TestFindFailedLeaf(t *testing.T) {
	t.Run("finds failed shell step", func(t *testing.T) {
		root := &StepNode{ID: "root", Type: NodeRoot}
		shell := &StepNode{ID: "build", Type: NodeShell, Status: StatusFailed, Parent: root}
		root.Children = []*StepNode{shell}

		found := findFailedLeaf(root)
		if found != shell {
			t.Fatalf("expected %v, got %v", shell, found)
		}
	})

	t.Run("returns nil when no failed step", func(t *testing.T) {
		root := &StepNode{ID: "root", Type: NodeRoot}
		shell := &StepNode{ID: "build", Type: NodeShell, Status: StatusSuccess, Parent: root}
		root.Children = []*StepNode{shell}

		found := findFailedLeaf(root)
		if found != nil {
			t.Fatalf("expected nil, got %v", found)
		}
	})

	t.Run("finds deepest failed step in nested tree", func(t *testing.T) {
		root := &StepNode{ID: "root", Type: NodeRoot, Status: StatusFailed}
		loop := &StepNode{ID: "loop", Type: NodeLoop, Status: StatusFailed, Parent: root}
		iter := &StepNode{ID: "loop", Type: NodeIteration, Status: StatusFailed, Parent: loop}
		shell := &StepNode{ID: "step", Type: NodeShell, Status: StatusFailed, Parent: iter}
		iter.Children = []*StepNode{shell}
		loop.Children = []*StepNode{iter}
		root.Children = []*StepNode{loop}

		found := findFailedLeaf(root)
		if found != shell {
			t.Fatalf("expected deepest failed shell %v, got %v", shell, found)
		}
	})
}

// ---- Deferred alt-screen tests ----

func TestLiveRun_ViewEmptyBeforeAltScreen(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)
	// FromLiveRun starts with altScreen=false
	if m.altScreen {
		t.Fatal("expected altScreen=false for FromLiveRun")
	}
	if got := m.View(); got != "" {
		t.Fatalf("expected empty view before alt-screen, got %q", got)
	}
}

func TestNonLiveRun_AltScreenImmediate(t *testing.T) {
	m := newTestModel(simpleTree(), FromList)
	if !m.altScreen {
		t.Fatal("expected altScreen=true for FromList")
	}
	if got := m.View(); got == "" {
		t.Fatal("expected non-empty view for FromList")
	}
}

func TestDeferredAltScreen_EntersOnTimer(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)
	m.termWidth = 120
	m.termHeight = 40

	updated, cmd := m.Update(deferredAltScreenMsg{})
	m = updated.(*Model)

	if !m.altScreen {
		t.Fatal("expected altScreen=true after deferred timer")
	}
	// cmd should include EnterAltScreen
	if cmd == nil {
		t.Fatal("expected non-nil cmd")
	}
}

func TestDeferredAltScreen_SuppressedBySuspend(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)

	// SuspendedMsg arrives before the timer
	updated, _ := m.Update(liverun.SuspendedMsg{})
	m = updated.(*Model)

	if !m.suppressAltScreen {
		t.Fatal("expected suppressAltScreen=true after SuspendedMsg")
	}

	// Timer fires — should be suppressed
	updated, cmd := m.Update(deferredAltScreenMsg{})
	m = updated.(*Model)

	if m.altScreen {
		t.Fatal("expected altScreen to remain false after suppressed timer")
	}
	if cmd != nil {
		t.Fatal("expected nil cmd when timer is suppressed")
	}
}

func TestShowTUIMsg_EntersAltScreen(t *testing.T) {
	m := newTestModel(simpleTree(), FromLiveRun)
	m.suppressAltScreen = true // was previously suppressed

	updated, cmd := m.Update(liverun.ShowTUIMsg{})
	m = updated.(*Model)

	if !m.altScreen {
		t.Fatal("expected altScreen=true after ShowTUIMsg")
	}
	if m.suppressAltScreen {
		t.Fatal("expected suppressAltScreen cleared by ShowTUIMsg")
	}
	if cmd == nil {
		t.Fatal("expected non-nil cmd for EnterAltScreen")
	}
}

func TestShowTUIMsg_NoOpWhenAlreadyInAltScreen(t *testing.T) {
	m := newTestModel(simpleTree(), FromList) // altScreen=true already

	_, cmd := m.Update(liverun.ShowTUIMsg{})

	if cmd != nil {
		t.Fatal("expected nil cmd when already in alt-screen")
	}
}

func TestSuspendedMsg_PreservesManualDrillInWhenActiveOutside(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	stepA := &StepNode{ID: "stepA", Type: NodeShell, Status: StatusSuccess, Parent: root}
	subwf := &StepNode{ID: "subwf", Type: NodeSubWorkflow, Status: StatusSuccess, Parent: root, SubLoaded: true}
	stepB := &StepNode{ID: "stepB", Type: NodeShell, Status: StatusSuccess, Parent: subwf}
	subwf.Children = []*StepNode{stepB}
	stepC := &StepNode{ID: "stepC", Type: NodeInteractiveAgent, Status: StatusInProgress, Parent: root}
	root.Children = []*StepNode{stepA, subwf, stepC}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true
	m.path = []*StepNode{root, subwf}
	m.cursor = 0
	m.followActive = false
	m.followTail = true
	m.activeStepPrefix = "[stepC]"

	m.Update(liverun.SuspendedMsg{})

	if len(m.path) != 2 || m.path[1] != subwf {
		t.Fatalf("path should retain explicit drill scope, got %d segments", len(m.path))
	}
	if m.followActive || !m.followTail {
		t.Fatalf("suspend follow flags = active:%v tail:%v, want active:false tail:true", m.followActive, m.followTail)
	}
	if m.selectedNode() != stepB {
		t.Fatalf("selected = %v, want scoped stepB", m.selectedNode())
	}
}

func TestSuspendedMsg_PreservesPausedSelectionWhenActiveInside(t *testing.T) {
	root := &StepNode{ID: "wf", Type: NodeRoot, Status: StatusInProgress}
	stepA := &StepNode{ID: "stepA", Type: NodeShell, Status: StatusSuccess, Parent: root}
	subwf := &StepNode{ID: "subwf", Type: NodeSubWorkflow, Status: StatusInProgress, Parent: root, SubLoaded: true}
	stepB1 := &StepNode{ID: "stepB1", Type: NodeShell, Status: StatusSuccess, Parent: subwf}
	stepB2 := &StepNode{ID: "stepB2", Type: NodeInteractiveAgent, Status: StatusInProgress, Parent: subwf}
	subwf.Children = []*StepNode{stepB1, stepB2}
	root.Children = []*StepNode{stepA, subwf}

	m := newTestModel(&Tree{Root: root}, FromLiveRun)
	m.running = true
	m.path = []*StepNode{root, subwf}
	m.cursor = 0
	m.followActive = false
	m.activeStepPrefix = "[subwf, stepB2]"

	m.Update(liverun.SuspendedMsg{})

	if len(m.path) != 2 {
		t.Fatalf("path len = %d, want 2 (drill-in preserved when active is inside)", len(m.path))
	}
	if m.path[1] != subwf {
		t.Fatal("path[1] should still be subwf")
	}
	if m.followActive || m.followTail {
		t.Fatalf("suspend follow flags = active:%v tail:%v, want both false", m.followActive, m.followTail)
	}
	if m.cursor != 0 {
		t.Fatalf("cursor = %d, want 0 (manual selection preserved)", m.cursor)
	}
}

func TestModelOriginCwd(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		name := "unknown origin"
		if recorded {
			name = "recorded origin"
		}
		t.Run(name, func(t *testing.T) {
			dirs := scenarioA(t)
			want := ""
			if recorded {
				want = dirs.root
			}
			writeMeta(t, dirs.projectDir, want)
			m, err := New(dirs.sessionDir, dirs.projectDir, FromInspect)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, m.OriginCwd()); diff != "" {
				t.Errorf("OriginCwd (-want +got):\n%s", diff)
			}
		})
	}
}
