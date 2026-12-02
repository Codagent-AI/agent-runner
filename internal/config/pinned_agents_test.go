package config

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestWithPinnedAgentsOverridesProviderAndModel(t *testing.T) {
	base := &Config{ActiveAgents: map[string]*Agent{
		"base":        {DefaultMode: "autonomous", CLI: "codex", Model: "gpt-5.2", Effort: "high"},
		"implementor": {Extends: "base"},
		"lead":        {DefaultMode: "interactive", CLI: "claude"},
	}}
	pinned := base.WithPinnedAgents(map[string]PinnedAgent{
		// An empty pinned model must clear the profile's current model.
		"implementor": {CLI: "claude"},
	})

	got, err := pinned.Resolve("implementor")
	if err != nil {
		t.Fatal(err)
	}
	want := &ResolvedAgent{DefaultMode: "autonomous", CLI: "claude", Effort: "high"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("pinned implementor mismatch (-want +got):\n%s", diff)
	}

	if got, _ := base.Resolve("implementor"); got.CLI != "codex" {
		t.Fatalf("WithPinnedAgents mutated the original config: %+v", got)
	}
	if got, _ := pinned.Resolve("lead"); got.CLI != "claude" || got.Model != "" {
		t.Fatalf("unpinned lead = %+v, want current profile values", got)
	}
}

func TestEffectiveAgentsReportsResolvedProviderAndModel(t *testing.T) {
	cfg := &Config{ActiveAgents: map[string]*Agent{
		"base":        {DefaultMode: "autonomous", CLI: "codex", Model: "gpt-5.2"},
		"implementor": {Extends: "base", Model: "gpt-5.2-mini"},
		"broken":      {Extends: "missing"},
	}}
	want := map[string]PinnedAgent{
		"base":        {CLI: "codex", Model: "gpt-5.2"},
		"implementor": {CLI: "codex", Model: "gpt-5.2-mini"},
	}
	if diff := cmp.Diff(want, cfg.EffectiveAgents()); diff != "" {
		t.Fatalf("effective agents mismatch (-want +got):\n%s", diff)
	}
}
