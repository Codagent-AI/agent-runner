// Package config loads, validates, and resolves agent configurations from
// project-local and optional global config files.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Agent represents a named agent as declared in config YAML.
// All fields are optional; an agent without Extends must supply at least
// DefaultMode and CLI.
type Agent struct {
	DefaultMode  string `yaml:"default_mode,omitempty"`
	CLI          string `yaml:"cli,omitempty"`
	Model        string `yaml:"model,omitempty"`
	Effort       string `yaml:"effort,omitempty"`
	SystemPrompt string `yaml:"system_prompt,omitempty"`
	Extends      string `yaml:"extends,omitempty"`
}

// ResolvedAgent is a fully-merged agent after walking the extends chain.
// DefaultMode and CLI are guaranteed populated. Model, Effort, and
// SystemPrompt may be empty (meaning "not set").
type ResolvedAgent struct {
	DefaultMode  string
	CLI          string
	Model        string
	Effort       string
	SystemPrompt string
	Deprecations []Deprecation
}

// Deprecation describes a supported legacy agent name and its canonical
// replacement. Callers decide how and where to surface this metadata.
type Deprecation struct {
	Alias     string
	Canonical string
}

func (d Deprecation) String() string {
	return fmt.Sprintf("agent profile %q is deprecated; use %q", d.Alias, d.Canonical)
}

// ProfileSet is a named collection of agents, optionally inheriting from
// another profile set.
type ProfileSet struct {
	Extends string            `yaml:"extends,omitempty"`
	Agents  map[string]*Agent `yaml:"agents"`
}

// Config is the top-level configuration after loading, merging, and active-profile
// selection. ActiveAgents holds the agents for the selected profile set.
type Config struct {
	ActiveProfile         string
	ResolvedProfile       string
	ProfileSource         ProfileSource
	ProfileOverrideOrigin ProfileOrigin
	Profiles              map[string]*ProfileSet
	ActiveAgents          map[string]*Agent
	Deprecations          []Deprecation
	// PinnedAgents fixes the provider (CLI) and model that Resolve returns for
	// the named roles, regardless of the active profile's current values. It
	// is set when resuming a run that recorded its effective agents.
	PinnedAgents map[string]PinnedAgent
}

// PinnedAgent is a provider and model recorded for one agent role.
type PinnedAgent struct {
	CLI   string
	Model string
}

// WithPinnedAgents returns a copy of c whose Resolve reports the pinned
// provider and model for each listed role. c itself is not modified.
func (c *Config) WithPinnedAgents(pins map[string]PinnedAgent) *Config {
	clone := *c
	clone.PinnedAgents = make(map[string]PinnedAgent, len(pins))
	for name, pin := range pins {
		clone.PinnedAgents[name] = pin
	}
	return &clone
}

// EffectiveAgents resolves every role in the active profile set and returns
// its provider and model. Existing pins are kept, including for roles that no
// longer resolve, so a failed resume cannot drop them. Unpinned roles that
// fail to resolve are omitted, since they cannot run either way.
func (c *Config) EffectiveAgents() map[string]PinnedAgent {
	if len(c.ActiveAgents) == 0 && len(c.PinnedAgents) == 0 {
		return nil
	}
	out := make(map[string]PinnedAgent, len(c.ActiveAgents)+len(c.PinnedAgents))
	for name, pin := range c.PinnedAgents {
		out[name] = pin
	}
	for name := range c.ActiveAgents {
		resolved, err := c.Resolve(name)
		if err != nil {
			continue
		}
		out[name] = PinnedAgent{CLI: resolved.CLI, Model: resolved.Model}
	}
	return out
}

// ProfileSource identifies how the selected profile set was chosen.
type ProfileSource string

const (
	ProfileSourceOverride ProfileSource = "override"
	ProfileSourceConfig   ProfileSource = "config"
	ProfileSourceDefault  ProfileSource = "default"
)

// ProfileOrigin identifies which caller supplied a profile-set override. Its
// value doubles as the human-readable label used in error messages, but callers
// and consumers MUST compare against these constants rather than the literal
// text, so that adding an origin is a deliberate, greppable change.
//
// Any code that maps an origin onto reported values (see the audit run_start
// entry) must handle every constant declared here.
type ProfileOrigin string

const (
	// OriginFlag marks an override supplied by the --profile CLI flag.
	OriginFlag ProfileOrigin = "--profile flag"
	// OriginState marks an override read back from a resumed run's state file.
	OriginState ProfileOrigin = "run state file"
)

// ProfileOverride selects a profile set for one config load. Origin identifies
// the caller that supplied it and is used in errors and reporting.
type ProfileOverride struct {
	Name   string
	Origin ProfileOrigin
}

// parsedFile is the internal representation of one loaded config file.
type parsedFile struct {
	ActiveProfile string
	Profiles      map[string]*ProfileSet
}

// legacyAgentKeys are direct fields of the old flat agent bundle shape.
// Their presence at the profile-set level indicates a legacy config.
var legacyAgentKeys = map[string]bool{
	"default_mode":  true,
	"cli":           true,
	"model":         true,
	"effort":        true,
	"system_prompt": true,
}

var validEffort = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true}
var validDefaultMode = map[string]bool{"interactive": true, "autonomous": true}
var validCLI = map[string]bool{"claude": true, "codex": true, "copilot": true, "cursor": true, "opencode": true}

var userHomeDir = os.UserHomeDir

var canonicalAgentAliases = map[string]string{
	"planner":  "lead",
	"reviewer": "crosscheck",
}

// CanonicalAgentName returns the canonical name accepted by profile
// resolution, plus deprecation metadata when name is a supported alias.
func CanonicalAgentName(name string) (string, *Deprecation) {
	canonical, ok := canonicalAgentAliases[name]
	if !ok {
		return name, nil
	}
	return canonical, &Deprecation{Alias: name, Canonical: canonical}
}

// Load returns a configuration by layering three sources: built-in defaults,
// an optional global config at ~/.agent-runner/config.yaml, and an optional
// project config at path. Missing files are treated as empty layers; Load
// SHALL NOT create either file on disk. Layers are applied
// defaults → global → project, so global can override defaults and project
// can override both. Within a profile set, an agent whose name appears in a
// higher layer replaces the lower-layer agent wholesale (no field-level
// merge). Legacy flat shapes are rejected with an actionable error.
func Load(path string) (*Config, error) {
	return LoadWithProfile(path, ProfileOverride{})
}

// LoadWithProfile loads layered config and optionally selects a profile set
// supplied by the caller rather than active_profile or the default fallback.
func LoadWithProfile(path string, override ProfileOverride) (*Config, error) {
	var globalFile *parsedFile
	if globalPath, err := globalConfigPath(); err == nil {
		gf, gErr := loadFileOptional(globalPath, true)
		if gErr != nil {
			return nil, fmt.Errorf("loading global config %s: %w", globalPath, gErr)
		}
		globalFile = gf
	}

	projectFile, err := loadFileOptional(path, false)
	if err != nil {
		return nil, fmt.Errorf("loading project config %s: %w", path, err)
	}

	cfg, err := buildConfig(defaultParsedFile(), globalFile, projectFile, override)
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func globalConfigPath() (string, error) {
	home, err := userHomeDir()
	if err != nil {
		return "", fmt.Errorf("determine home directory for global config: %w", err)
	}
	return filepath.Join(home, ".agent-runner", "config.yaml"), nil
}

func loadFileOptional(path string, isGlobal bool) (*parsedFile, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- config path is from internal caller
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading config: %w", err)
	}
	return parseConfigFile(data, path, isGlobal)
}

func parseConfigFile(data []byte, path string, isGlobal bool) (*parsedFile, error) {
	// First pass: detect legacy flat shape before any typed unmarshaling.
	if err := checkLegacyShape(data, path); err != nil {
		return nil, err
	}

	// Extract active_profile and enforce project-only rule.
	var header struct {
		ActiveProfile string `yaml:"active_profile"`
	}
	if err := yaml.Unmarshal(data, &header); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if isGlobal && header.ActiveProfile != "" {
		return nil, fmt.Errorf("active_profile is not allowed in the global config")
	}

	// Second pass: parse into typed struct.
	var raw struct {
		Profiles map[string]*ProfileSet `yaml:"profiles"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	// Normalize nil ProfileSets (e.g. `profiles:\n  name:\n`).
	for name, ps := range raw.Profiles {
		if ps == nil {
			raw.Profiles[name] = &ProfileSet{}
		}
	}

	return &parsedFile{
		ActiveProfile: header.ActiveProfile,
		Profiles:      raw.Profiles,
	}, nil
}

// checkLegacyShape inspects each profile-set value for legacy agent-bundle
// fields. If found, it returns an error instructing the user to restructure.
func checkLegacyShape(data []byte, path string) error {
	var raw struct {
		Profiles map[string]interface{} `yaml:"profiles"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}
	for name, value := range raw.Profiles {
		if value == nil {
			continue
		}
		valueMap, ok := value.(map[string]interface{})
		if !ok {
			continue // not a mapping; typed parse will error later
		}
		if err := validateProfileSetShape(path, name, valueMap); err != nil {
			return err
		}
		if isLegacyAgentMap(valueMap) {
			return fmt.Errorf(
				"%s: entry %q looks like a legacy agent bundle; "+
					"restructure it under profiles.<set_name>.agents.%s",
				path, name, name,
			)
		}
	}
	return nil
}

func validateProfileSetShape(path, name string, m map[string]interface{}) error {
	if extends, ok := m["extends"]; ok && extends != nil {
		if _, ok := extends.(string); !ok {
			return fmt.Errorf("%s: profile set %q: extends must be a single profile set name", path, name)
		}
	}
	return nil
}

// isLegacyAgentMap returns true when a profile-set value map has legacy
// agent-bundle fields (default_mode, cli, model, etc.) but no "agents" key.
func isLegacyAgentMap(m map[string]interface{}) bool {
	if _, hasAgents := m["agents"]; hasAgents {
		return false
	}
	for key := range m {
		if legacyAgentKeys[key] {
			return true
		}
	}
	return false
}

// buildConfig layers the given parsed files (defaults → global → project),
// selects the active profile set from the project layer, and returns a
// fully-populated Config. nil layers are skipped. active_profile is read
// only from the last layer (project).
func buildConfig(defaults, global, project *parsedFile, overrides ...ProfileOverride) (*Config, error) {
	layers := []*parsedFile{defaults, global, project}
	deprecationsByProfile := map[string][]Deprecation{}
	for i, layer := range layers {
		canonical, warnings, err := canonicalizeLayer(layer)
		if err != nil {
			return nil, err
		}
		layers[i] = canonical
		for profileName, profileWarnings := range warnings {
			deprecationsByProfile[profileName] = AppendDeprecations(
				deprecationsByProfile[profileName],
				profileWarnings...,
			)
		}
	}
	defaults, global, project = layers[0], layers[1], layers[2]

	merged := mergeProfileSets(defaults, global, project)
	resolved, err := resolveProfileSetExtends(merged)
	if err != nil {
		return nil, err
	}

	var activeProfile string
	if project != nil {
		activeProfile = project.ActiveProfile
	}

	override := ProfileOverride{}
	if len(overrides) > 0 {
		override = overrides[0]
	}
	selectedName := override.Name
	source := ProfileSourceOverride
	if selectedName == "" {
		selectedName = activeProfile
		source = ProfileSourceConfig
	}
	if selectedName == "" {
		selectedName = "default"
		source = ProfileSourceDefault
	}

	selectedSet, ok := resolved[selectedName]
	if !ok {
		if override.Name != "" {
			available := make([]string, 0, len(resolved))
			for name := range resolved {
				available = append(available, name)
			}
			sort.Strings(available)
			origin := override.Origin
			if origin == "" {
				origin = "caller-supplied profile override"
			}
			return nil, fmt.Errorf("profile set %q requested by %s does not exist in the merged config; available profile sets: %s", selectedName, origin, strings.Join(available, ", "))
		}
		if activeProfile != "" {
			return nil, fmt.Errorf("active_profile %q does not exist in the merged config", selectedName)
		}
		return nil, fmt.Errorf("no profile set named %q found; define a 'default' profile set or set active_profile explicitly", selectedName)
	}

	activeAgents := selectedSet.Agents
	if activeAgents == nil {
		activeAgents = map[string]*Agent{}
	}

	return &Config{
		ActiveProfile:         activeProfile,
		ResolvedProfile:       selectedName,
		ProfileSource:         source,
		ProfileOverrideOrigin: override.Origin,
		Profiles:              resolved,
		ActiveAgents:          activeAgents,
		Deprecations:          activeProfileDeprecations(merged, selectedName, deprecationsByProfile),
	}, nil
}

func canonicalizeLayer(layer *parsedFile) (*parsedFile, map[string][]Deprecation, error) {
	if layer == nil {
		return nil, nil, nil
	}
	canonical := &parsedFile{
		ActiveProfile: layer.ActiveProfile,
		Profiles:      make(map[string]*ProfileSet, len(layer.Profiles)),
	}
	deprecations := map[string][]Deprecation{}
	for setName, profileSet := range layer.Profiles {
		if profileSet == nil {
			canonical.Profiles[setName] = &ProfileSet{}
			continue
		}
		agents := profileSet.Agents
		for alias, canonicalName := range canonicalAgentAliases {
			_, hasAlias := agents[alias]
			_, hasCanonical := agents[canonicalName]
			if hasAlias && hasCanonical {
				return nil, nil, fmt.Errorf(
					"profile set %q declares both %q and its deprecated alias %q; keep %q and remove %q",
					setName, canonicalName, alias, canonicalName, alias,
				)
			}
		}
		canonicalAgents := make(map[string]*Agent, len(agents))
		for name, agent := range agents {
			canonicalName, warning := CanonicalAgentName(name)
			if warning != nil {
				deprecations[setName] = AppendDeprecations(deprecations[setName], *warning)
			}
			if agent == nil {
				canonicalAgents[canonicalName] = nil
				continue
			}
			cloned := *agent
			if cloned.Extends != "" {
				cloned.Extends, warning = CanonicalAgentName(cloned.Extends)
				if warning != nil {
					deprecations[setName] = AppendDeprecations(deprecations[setName], *warning)
				}
			}
			canonicalAgents[canonicalName] = &cloned
		}
		canonical.Profiles[setName] = &ProfileSet{
			Extends: profileSet.Extends,
			Agents:  canonicalAgents,
		}
	}
	return canonical, deprecations, nil
}

func activeProfileDeprecations(
	profileSets map[string]*ProfileSet,
	selectedName string,
	deprecationsByProfile map[string][]Deprecation,
) []Deprecation {
	var deprecations []Deprecation
	visited := map[string]bool{}
	for selectedName != "" && !visited[selectedName] {
		visited[selectedName] = true
		deprecations = AppendDeprecations(deprecations, deprecationsByProfile[selectedName]...)
		profileSet := profileSets[selectedName]
		if profileSet == nil {
			break
		}
		selectedName = profileSet.Extends
	}
	return deprecations
}

// AppendDeprecations adds deprecations whose aliases are not already present.
func AppendDeprecations(existing []Deprecation, additions ...Deprecation) []Deprecation {
	for _, addition := range additions {
		seen := false
		for _, current := range existing {
			if current.Alias == addition.Alias {
				seen = true
				break
			}
		}
		if !seen {
			existing = append(existing, addition)
		}
	}
	return existing
}

// mergeProfileSets layers defaults, global, and project config. For each
// profile set name, agents from later layers override agents of the same name
// from earlier layers. Built-in agents remain fallbacks unless a user layer
// explicitly gives that profile set a parent, in which case the selected
// parent's agents are the fallback instead.
func mergeProfileSets(defaults *parsedFile, userLayers ...*parsedFile) map[string]*ProfileSet {
	userExtendedSets := map[string]bool{}
	for _, layer := range userLayers {
		if layer == nil {
			continue
		}
		for name, ps := range layer.Profiles {
			if ps != nil && ps.Extends != "" {
				userExtendedSets[name] = true
			}
		}
	}

	layers := append([]*parsedFile{defaults}, userLayers...)
	result := map[string]*ProfileSet{}
	for layerIndex, layer := range layers {
		if layer == nil {
			continue
		}
		for name, ps := range layer.Profiles {
			existing, ok := result[name]
			if !ok {
				existing = &ProfileSet{Agents: map[string]*Agent{}}
				result[name] = existing
			}
			if ps == nil {
				continue
			}
			if ps.Extends != "" {
				existing.Extends = ps.Extends
			}
			if layerIndex == 0 && userExtendedSets[name] {
				continue
			}
			for agentName, agent := range ps.Agents {
				existing.Agents[agentName] = agent
			}
		}
	}
	return result
}

func resolveProfileSetExtends(profileSets map[string]*ProfileSet) (map[string]*ProfileSet, error) {
	resolved := make(map[string]*ProfileSet, len(profileSets))

	var resolveOne func(name string, path []string) (*ProfileSet, error)
	resolveOne = func(name string, path []string) (*ProfileSet, error) {
		if ps, ok := resolved[name]; ok {
			return ps, nil
		}

		if cycleStart := pathIndex(path, name); cycleStart >= 0 {
			cycle := append(append([]string{}, path[cycleStart:]...), name)
			return nil, fmt.Errorf("cycle in profile set extends chain: %s", strings.Join(cycle, " -> "))
		}

		ps, ok := profileSets[name]
		if !ok {
			return nil, fmt.Errorf("profile set %q does not exist", name)
		}

		path = append(path, name)
		effectiveAgents := map[string]*Agent{}
		if ps.Extends != "" {
			parent, ok := profileSets[ps.Extends]
			if !ok || parent == nil {
				return nil, fmt.Errorf("profile set %q: extends %q which does not exist", name, ps.Extends)
			}
			parentResolved, err := resolveOne(ps.Extends, path)
			if err != nil {
				return nil, err
			}
			for agentName, agent := range parentResolved.Agents {
				effectiveAgents[agentName] = agent
			}
		}
		for agentName, agent := range ps.Agents {
			effectiveAgents[agentName] = agent
		}

		resolvedPS := &ProfileSet{
			Extends: ps.Extends,
			Agents:  effectiveAgents,
		}
		resolved[name] = resolvedPS
		return resolvedPS, nil
	}

	for name := range profileSets {
		if _, err := resolveOne(name, nil); err != nil {
			return nil, err
		}
	}

	return resolved, nil
}

func pathIndex(path []string, target string) int {
	for i, name := range path {
		if name == target {
			return i
		}
	}
	return -1
}

// Resolve walks the extends chain for the named agent in the active profile set
// and returns a fully-merged ResolvedAgent. Child fields override parent fields.
func (c *Config) Resolve(name string) (*ResolvedAgent, error) {
	canonicalName, warning := CanonicalAgentName(name)
	if _, ok := c.ActiveAgents[canonicalName]; !ok {
		return nil, fmt.Errorf("agent %q not found in active profile", name)
	}

	var chain []string
	visited := map[string]bool{}
	cur := canonicalName
	for cur != "" {
		if visited[cur] {
			return nil, fmt.Errorf("cycle in extends chain: %s", strings.Join(append(chain, cur), " -> "))
		}
		visited[cur] = true
		chain = append(chain, cur)

		a, ok := c.ActiveAgents[cur]
		if !ok {
			return nil, fmt.Errorf("agent %q (referenced by extends) not found in active profile", cur)
		}
		if a == nil {
			return nil, fmt.Errorf("agent %q is nil", cur)
		}
		cur = a.Extends
	}

	ra := &ResolvedAgent{}
	if warning != nil {
		ra.Deprecations = []Deprecation{*warning}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		a := c.ActiveAgents[chain[i]]
		if a.DefaultMode != "" {
			ra.DefaultMode = a.DefaultMode
		}
		if a.CLI != "" {
			ra.CLI = a.CLI
		}
		if a.Model != "" {
			ra.Model = a.Model
		}
		if a.Effort != "" {
			ra.Effort = a.Effort
		}
		if a.SystemPrompt != "" {
			ra.SystemPrompt = a.SystemPrompt
		}
	}
	if pin, ok := c.PinnedAgents[canonicalName]; ok {
		ra.CLI = pin.CLI
		ra.Model = pin.Model
	}
	return ra, nil
}

// validate checks all agents in all profile sets for completeness and correctness.
func (c *Config) validate() error {
	for setName, ps := range c.Profiles {
		if ps == nil {
			continue
		}
		if err := validateAgentMap(setName, ps.Agents); err != nil {
			return err
		}
	}
	return nil
}

// validateAgentMap validates all agents in a single profile set's agents map.
func validateAgentMap(setName string, agents map[string]*Agent) error {
	for name, a := range agents {
		if a == nil {
			return fmt.Errorf("agent %q in profile set %q must not be empty", name, setName)
		}
		if a.Extends != "" {
			if _, ok := agents[a.Extends]; !ok {
				return fmt.Errorf("agent %q in profile set %q: extends %q which does not exist", name, setName, a.Extends)
			}
		}
		if a.Extends == "" {
			if a.DefaultMode == "" {
				return fmt.Errorf("agent %q in profile set %q: base agent (no extends) must have default_mode", name, setName)
			}
			if a.CLI == "" {
				return fmt.Errorf("agent %q in profile set %q: base agent (no extends) must have cli", name, setName)
			}
		}
		if a.DefaultMode != "" && !validDefaultMode[a.DefaultMode] {
			return fmt.Errorf("agent %q in profile set %q: invalid default_mode %q (must be interactive or autonomous)", name, setName, a.DefaultMode)
		}
		if a.Effort != "" && !validEffort[a.Effort] {
			return fmt.Errorf("agent %q in profile set %q: invalid effort %q (must be low, medium, high, or xhigh)", name, setName, a.Effort)
		}
		if a.CLI != "" && !validCLI[a.CLI] {
			return fmt.Errorf("agent %q in profile set %q: invalid cli %q (must be claude, codex, copilot, cursor, or opencode)", name, setName, a.CLI)
		}
	}

	for name := range agents {
		if err := detectAgentCycle(agents, name); err != nil {
			return fmt.Errorf("profile set %q: %w", setName, err)
		}
	}
	return nil
}

// detectAgentCycle walks the extends chain from the given agent name and returns
// an error if a cycle is found.
func detectAgentCycle(agents map[string]*Agent, name string) error {
	visited := map[string]bool{}
	cur := name
	var path []string
	for cur != "" {
		if visited[cur] {
			return fmt.Errorf("cycle in extends chain: %s", strings.Join(append(path, cur), " -> "))
		}
		visited[cur] = true
		path = append(path, cur)
		a := agents[cur]
		if a == nil {
			return fmt.Errorf("agent %q is nil", cur)
		}
		cur = a.Extends
	}
	return nil
}

func defaultParsedFile() *parsedFile {
	agents := map[string]*Agent{
		"interactive_base": {DefaultMode: "interactive", CLI: "claude", Model: "opus", Effort: "high"},
		"autonomous_base":  {DefaultMode: "autonomous", CLI: "claude", Model: "opus", Effort: "high"},
		"lead":             {Extends: "interactive_base"},
		"crosscheck":       {Extends: "autonomous_base"},
		"implementor":      {Extends: "autonomous_base"},
		"tester":           {DefaultMode: "autonomous", CLI: "claude", Model: "sonnet", Effort: "high"},
		"summarizer":       {DefaultMode: "autonomous", CLI: "claude", Model: "haiku", Effort: "low"},
	}
	return &parsedFile{
		Profiles: map[string]*ProfileSet{
			"default": {Agents: agents},
		},
	}
}
