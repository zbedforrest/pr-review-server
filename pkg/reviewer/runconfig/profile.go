package runconfig

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
)

// Review profiles name a complete pipeline shape. Full is the historical
// first-pass-plus-agent pipeline. Lite, the default, runs several cheap
// agents on one PR and merges their findings. lite_classic and lite_plus are
// the single-agent flavors measured in the solo campaign; lite_classic is
// also lite's fallback, and runs recorded as lite before the ensemble are
// lite_classic runs.
const (
	ProfileFull        = "full"
	ProfileLite        = "lite"
	ProfileLiteClassic = "lite_classic"
	ProfileLitePlus    = "lite_plus"

	PromptPipeline    = "pipeline"
	PromptLiteArmA    = "lite_arm_a"
	PromptLiteArmASub = "lite_arm_a_sub"
	// PromptLiteArmAV2 is the measured Arm A text with a compact output
	// contract: the lite default since the 2026-09-18 iteration. V2Sub adds
	// the sub-agent sentence for lite_plus; V3 is V2 with bug memory, kept
	// selectable as the measured control. lite_arm_a and lite_arm_a_sub stay
	// selectable as the legacy shapes.
	PromptLiteArmAV2       = "lite_arm_a_v2"
	PromptLiteArmAV2Sub    = "lite_arm_a_v2_sub"
	PromptLiteArmAV3       = "lite_arm_a_v3"
	PromptLiteArmAV2Budget = "lite_arm_a_v2_budget"

	// ToolsDefault and ToolsWithAgent give a review agent no tool that runs a
	// command or opens a connection. The Shell sets add Bash and are used
	// only under AGENT_SHELL=on.
	ToolsDefault        = "Read,Grep,Glob"
	ToolsWithAgent      = "Read,Grep,Glob,Agent"
	ToolsShell          = "Read,Grep,Glob,Bash"
	ToolsShellWithAgent = "Read,Grep,Glob,Bash,Agent"

	// LiteModel is the agent model lite_classic and lite_plus pin;
	// deployments admit it regardless of their own agent model allowlist.
	LiteModel = "claude-fable-5-1"

	liteBackend          = "claude"
	liteModel            = LiteModel
	liteEffort           = "medium"
	liteWallClockSeconds = 300
	liteMaxTurns         = 60
	// liteCappedDiffWallClockSeconds replaces liteWallClockSeconds at run time
	// when the inlined diff hit the 60k-char cap: both wall-clock kills in the
	// v2 validation were capped diffs. It is part of the lite default, so it
	// never counts as a deviation.
	liteCappedDiffWallClockSeconds = 360
	litePlusWallClockSeconds       = 600
	litePlusMaxTurns               = 120

	// EnsembleModel and EnsembleMergeModel are what lite pins:
	// the agent every run uses and the model that writes the merged review.
	// Deployments admit them regardless of their own allowlists.
	EnsembleModel         = "deepseek/deepseek-v4.1-flash"
	EnsembleMergeModel    = "anthropic/claude-opus-5.5"
	ensembleBackend       = "openrouter"
	ensembleEffort        = "high"
	ensembleWallClockSecs = 360
	ensembleMaxTurns      = 120
	// Launch five, merge the first four valid runs, and fall back to a
	// single lite review when fewer than two runs produce valid output.
	ensembleRuns     = 5
	ensembleQuorum   = 4
	ensembleMinValid = 2
	// A CRITICAL that only one of the merged runs saw is a MEDIUM: the audit
	// traced every confirmed lite false positive to a lone-run CRITICAL.
	ensembleMinSupportCritical = 2
)

var agentShell atomic.Bool

// SetAgentShell records the deployment's AGENT_SHELL switch. It is off until
// the server sets it, so tools built on this package never get a shell.
func SetAgentShell(on bool) { agentShell.Store(on) }

// AgentShellEnabled reports whether review agents may have the Bash tool.
func AgentShellEnabled() bool { return agentShell.Load() }

// DefaultTools is the tool list a review agent gets, with the Agent tool
// when subAgents is set.
func DefaultTools(subAgents bool) string {
	switch shell := AgentShellEnabled(); {
	case shell && subAgents:
		return ToolsShellWithAgent
	case shell:
		return ToolsShell
	case subAgents:
		return ToolsWithAgent
	}
	return ToolsDefault
}

// WithoutShell drops Bash from a tool list.
func WithoutShell(tools string) string {
	var kept []string
	for _, tool := range strings.Split(tools, ",") {
		if tool = strings.TrimSpace(tool); tool != "" && tool != "Bash" {
			kept = append(kept, tool)
		}
	}
	return strings.Join(kept, ",")
}

// LiteEnsembleModelEnv and LiteEnsembleEffortEnv let a deployment run lite's
// ensemble on another OpenRouter model or reasoning effort without a build.
const (
	LiteEnsembleModelEnv  = "LITE_ENSEMBLE_MODEL"
	LiteEnsembleEffortEnv = "LITE_ENSEMBLE_EFFORT"
)

// LiteEnsembleModel is the agent model lite's ensemble runs.
func LiteEnsembleModel() string {
	if model := strings.TrimSpace(os.Getenv(LiteEnsembleModelEnv)); model != "" {
		return model
	}
	return EnsembleModel
}

// LiteEnsembleEffort is the reasoning effort of lite's ensemble runs; a
// value the OpenRouter backend does not take leaves the default.
func LiteEnsembleEffort() string {
	switch effort := strings.ToLower(strings.TrimSpace(os.Getenv(LiteEnsembleEffortEnv))); effort {
	case "low", "medium", "high", "xhigh", "max":
		return effort
	}
	return ensembleEffort
}

// Ensemble configures a multi-agent review: Runs agents with the Agent
// settings, merged once Quorum of them have produced valid output. A run
// with no valid output counts against the quorum; with fewer than MinValid
// valid runs the review falls back to FallbackProfile.
type Ensemble struct {
	Runs            int    `json:"runs"`
	Quorum          int    `json:"quorum"`
	MinValid        int    `json:"min_valid"`
	MergeModel      string `json:"merge_model"`
	FallbackProfile string `json:"fallback_profile"`
	// MinSupportCritical downgrades a merged CRITICAL cited by fewer runs
	// than this to MEDIUM; zero or one keeps every CRITICAL.
	MinSupportCritical int `json:"min_support_critical,omitempty"`
	// FirstPass is the Lite first pass the deployment runs beside the
	// ensemble, nil when it is off, which keeps the config and hash unchanged.
	FirstPass *FirstPass `json:"first_pass,omitempty"`
}

var profileOrder = []string{ProfileFull, ProfileLite, ProfileLiteClassic, ProfileLitePlus}

// Profiles lists every selectable profile name in display order.
func Profiles() []string {
	return append([]string(nil), profileOrder...)
}

// KnownProfile reports whether name is a selectable profile.
func KnownProfile(name string) bool {
	switch name {
	case ProfileFull, ProfileLite, ProfileLiteClassic, ProfileLitePlus:
		return true
	}
	return false
}

// NormalizeProfile canonicalizes a caller-supplied profile name; "" is full.
func NormalizeProfile(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return ProfileFull
	}
	return name
}

// DegradedProfile is the cheaper equivalent to use when profile cannot run
// on a deployment (lite needs the OpenRouter backend), or "" when there is
// none. Callers try it before ever falling back to full.
func DegradedProfile(profile string) string {
	if NormalizeProfile(profile) == ProfileLite {
		return ProfileLiteClassic
	}
	return ""
}

// ProfileLabel is the human name shown on dashboards and in the summary footer.
func ProfileLabel(profile string) string {
	switch profile {
	case ProfileLite:
		return "Lite"
	case ProfileLiteClassic:
		return "Lite (Claude)"
	case ProfileLitePlus:
		return "Lite+"
	default:
		return "Full"
	}
}

// ProfileMaxWallClockSeconds and ProfileMaxTurns are the largest budgets any
// built-in profile needs; deployment ceilings must admit them.
func ProfileMaxWallClockSeconds() int { return litePlusWallClockSeconds }
func ProfileMaxTurns() int            { return litePlusMaxTurns }

// CappedDiffWallClockSeconds is the agent wall clock a run gets when its
// inlined diff was cut at the cap: the lite profile's 360 s, but only while
// the run still carries the profile's own 300 s (a caller-chosen wall clock
// stands as given). 0 means no change for every other profile.
func CappedDiffWallClockSeconds(effective Effective) int {
	if NormalizeProfile(effective.Profile) == ProfileLiteClassic && effective.Agent.WallClockSeconds == liteWallClockSeconds {
		return liteCappedDiffWallClockSeconds
	}
	return 0
}

// sizeWallClockTiers raise a lite agent's wall clock for large diffs, by the
// diff's changed lines (largest tier first). The default budget is sized for
// typical PRs; large ones time out on every run without it.
var sizeWallClockTiers = []struct{ lines, seconds int }{
	{3000, 900},
	{1500, 600},
	{800, 480},
}

// SizeWallClockSeconds is the agent wall clock a lite or lite_classic run
// gets for a diff of changedLines, while it still carries its profile's
// own wall clock (a caller-chosen wall clock stands as given). 0 means no
// change.
func SizeWallClockSeconds(effective Effective, changedLines int) int {
	switch {
	case NormalizeProfile(effective.Profile) == ProfileLite && effective.Agent.WallClockSeconds == ensembleWallClockSecs:
	case NormalizeProfile(effective.Profile) == ProfileLiteClassic && effective.Agent.WallClockSeconds == liteWallClockSeconds:
	default:
		return 0
	}
	for _, tier := range sizeWallClockTiers {
		if changedLines >= tier.lines {
			return tier.seconds
		}
	}
	return 0
}

// MaxSizeWallClockSeconds is the largest wall clock SizeWallClockSeconds can
// grant the run, for sizing the review's overall timeout.
func MaxSizeWallClockSeconds(effective Effective) int {
	return SizeWallClockSeconds(effective, sizeWallClockTiers[0].lines)
}

// LargestSizeWallClockSeconds is the top size tier, the ceiling a deployment
// needs for every tier to apply.
func LargestSizeWallClockSeconds() int {
	return sizeWallClockTiers[0].seconds
}

// ProfileNote is the operator-facing footnote to a profile's effective config,
// for behavior the fixed fields cannot show; "" when there is none.
func ProfileNote(profile string) string {
	tiers := fmt.Sprintf("grows to %d s from %d changed lines, %d s from %d, and %d s from %d (held to the deployment ceiling)",
		sizeWallClockTiers[2].seconds, sizeWallClockTiers[2].lines,
		sizeWallClockTiers[1].seconds, sizeWallClockTiers[1].lines,
		sizeWallClockTiers[0].seconds, sizeWallClockTiers[0].lines)
	switch NormalizeProfile(profile) {
	case ProfileLite:
		return "agent.wall_clock_seconds " + tiers + "; these are profile defaults, not deviations"
	case ProfileLiteClassic:
		return fmt.Sprintf("agent.wall_clock_seconds becomes %d when the inlined diff is cut at the 60000-character cap and %s; these are profile defaults, not deviations",
			liteCappedDiffWallClockSeconds, tiers)
	}
	return ""
}

// Expand returns the canonical effective config for profile. base is the
// deployment's full-pipeline default; full returns it with the profile fields
// made explicit, while lite and lite_plus replace every stage setting with the
// profile's fixed values regardless of deployment defaults.
func Expand(profile string, base Effective) (Effective, error) {
	profile = NormalizeProfile(profile)
	effective := base
	effective.SchemaVersion = SchemaVersion
	effective.Profile = profile
	switch profile {
	case ProfileFull:
		effective.Agent.Tools = DefaultTools(false)
		effective.Agent.Prompt = PromptPipeline
		effective.FirstPass.Enabled = true
		effective.Gates = true
		effective.BugMemory = true
	case ProfileLiteClassic, ProfileLitePlus:
		effective.Agent = Agent{
			Enabled: true, Backend: liteBackend, Model: liteModel, Effort: liteEffort,
			WallClockSeconds: liteWallClockSeconds, MaxTurns: liteMaxTurns,
			Tools: DefaultTools(false), Prompt: PromptLiteArmAV2,
		}
		if profile == ProfileLitePlus {
			effective.Agent.WallClockSeconds = litePlusWallClockSeconds
			effective.Agent.MaxTurns = litePlusMaxTurns
			effective.Agent.Tools = DefaultTools(true)
			effective.Agent.Prompt = PromptLiteArmAV2Sub
		}
		effective.FirstPass = FirstPass{}
		effective.RequiredChecks = false
		effective.Gates = false
		// Bug memory cost this agent 6.0 of 37 battery cases (lite_arm_a_v3
		// vs v2); the full pipeline keeps it.
		effective.BugMemory = false
	case ProfileLite:
		effective.Agent = Agent{
			Enabled: true, Backend: ensembleBackend, Model: LiteEnsembleModel(), Effort: LiteEnsembleEffort(),
			WallClockSeconds: ensembleWallClockSecs, MaxTurns: ensembleMaxTurns,
			Tools: DefaultTools(false), Prompt: PromptLiteArmAV2Budget,
		}
		effective.Ensemble = &Ensemble{
			Runs: ensembleRuns, Quorum: ensembleQuorum, MinValid: ensembleMinValid,
			MergeModel: EnsembleMergeModel, FallbackProfile: ProfileLiteClassic,
			MinSupportCritical: ensembleMinSupportCritical,
		}
		effective.FirstPass = FirstPass{}
		effective.RequiredChecks = false
		effective.Gates = false
		effective.BugMemory = false
	default:
		return Effective{}, invalid("profile", "unknown profile %q (want full, lite, lite_classic, or lite_plus)", profile)
	}
	// The pin is a property of the checkout, not of a stage, so every profile
	// keeps the deployment's setting.
	effective.Agent.PinBase = base.Agent.PinBase
	effective.Agent.TurnBudgetUnit, effective.Agent.TurnBudgetVersion = TurnBudgetSemantics(effective.Agent.Backend)
	return effective, nil
}

// ProfileDescription is the operator-facing account of which profile a run
// used and how, if at all, its effective config departs from that profile.
type ProfileDescription struct {
	// Profile is the canonical profile name; legacy configs report full.
	Profile string
	// Legacy is true for configs recorded before profiles existed.
	Legacy bool
	// Deviations lists each field that differs from the profile's canonical
	// expansion, e.g. "effort high (default medium)". Empty when exact.
	Deviations []string
}

// Custom reports whether the config deviates from its profile.
func (d ProfileDescription) Custom() bool { return len(d.Deviations) > 0 }

// Title renders the header line for reports: "Full", "Lite+",
// "Custom (based on Lite)" or "Full (legacy config)".
func (d ProfileDescription) Title() string {
	label := ProfileLabel(d.Profile)
	switch {
	case d.Legacy:
		return label + " (legacy config)"
	case d.Custom():
		return "Custom (based on " + label + ")"
	}
	return label
}

// Footer renders the summary-comment attribution: "" for an exact full run,
// otherwise "PRism Lite", "PRism Lite+ (custom)", "PRism Full (custom)".
func (d ProfileDescription) Footer() string {
	if d.Legacy || (d.Profile == ProfileFull && !d.Custom()) {
		return ""
	}
	footer := "PRism " + ProfileLabel(d.Profile)
	if d.Custom() {
		footer += " (custom)"
	}
	return footer
}

// DescribeProfile compares effective against its profile's canonical
// expansion. base is the deployment's full-pipeline default, which is the
// canonical expansion of the full profile; lite and lite_plus expansions are
// fixed and ignore it.
func DescribeProfile(effective Effective, base Effective) ProfileDescription {
	if effective.SchemaVersion < 4 || effective.Profile == "" {
		return ProfileDescription{Profile: ProfileFull, Legacy: true}
	}
	profile := NormalizeProfile(effective.Profile)
	if profile == ProfileLite && effective.Ensemble == nil {
		// Recorded before lite became the ensemble: a single-agent lite run.
		profile = ProfileLiteClassic
	}
	canonical, err := Expand(profile, base)
	if err != nil {
		return ProfileDescription{Profile: ProfileFull, Legacy: true}
	}
	var deviations []string
	note := func(name, got, want string) {
		if got != want {
			deviations = append(deviations, fmt.Sprintf("%s %s (default %s)", name, got, want))
		}
	}
	note("backend", effective.Agent.Backend, canonical.Agent.Backend)
	note("model", effective.Agent.Model, canonical.Agent.Model)
	note("effort", effective.Agent.Effort, canonical.Agent.Effort)
	note("wall clock", fmt.Sprintf("%d s", effective.Agent.WallClockSeconds), fmt.Sprintf("%d s", canonical.Agent.WallClockSeconds))
	note("max turns", fmt.Sprint(effective.Agent.MaxTurns), fmt.Sprint(canonical.Agent.MaxTurns))
	note("tools", effective.Agent.Tools, canonical.Agent.Tools)
	note("prompt", effective.Agent.Prompt, canonical.Agent.Prompt)
	note("agent", onOff(effective.Agent.Enabled), onOff(canonical.Agent.Enabled))
	note("pinned base", onOff(effective.Agent.PinBase), onOff(canonical.Agent.PinBase))
	note("first pass", onOff(effective.FirstPass.Enabled), onOff(canonical.FirstPass.Enabled))
	if effective.FirstPass.Enabled && canonical.FirstPass.Enabled {
		note("first-pass samples", fmt.Sprint(effective.FirstPass.Samples), fmt.Sprint(canonical.FirstPass.Samples))
		note("first-pass provider", effective.FirstPass.Provider, canonical.FirstPass.Provider)
		note("first-pass model", effective.FirstPass.Model, canonical.FirstPass.Model)
	}
	note("required checks", onOff(effective.RequiredChecks), onOff(canonical.RequiredChecks))
	note("gates", onOff(effective.Gates), onOff(canonical.Gates))
	note("bug memory", onOff(effective.BugMemory), onOff(canonical.BugMemory))
	return ProfileDescription{Profile: profile, Deviations: deviations}
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// ValidTools reports whether a tools allowlist is one the pipeline supports.
// Bash is accepted only while the deployment's shell switch is on.
func ValidTools(tools string) bool {
	if tools == "" {
		return false
	}
	seen := map[string]bool{}
	for _, tool := range strings.Split(tools, ",") {
		tool = strings.TrimSpace(tool)
		switch tool {
		case "Read", "Grep", "Glob", "Agent":
		case "Bash":
			if !AgentShellEnabled() {
				return false
			}
		default:
			return false
		}
		if seen[tool] {
			return false
		}
		seen[tool] = true
	}
	for _, required := range []string{"Read", "Grep", "Glob"} {
		if !seen[required] {
			return false
		}
	}
	return true
}

func validPrompt(prompt string) bool {
	return prompt == PromptPipeline || LitePrompt(prompt)
}

// LiteHygieneEnabled is the kill switch for the lite hygiene rules: the
// ensemble's lone-run CRITICAL downgrade and the failure of a lite run that
// executed no tool. LITE_HYGIENE=false restores the previous behaviour.
func LiteHygieneEnabled() bool {
	return os.Getenv("LITE_HYGIENE") != "false"
}

// ClaimEvidenceEnabled turns on the claim-evidence rules in the review
// agent prompts: a claim about third-party behaviour must cite the pinned
// source or a repo doc, and a regression claim must quote the removed base
// line. A prompt change, so AGENT_CLAIM_EVIDENCE=true, default off.
func ClaimEvidenceEnabled() bool {
	return os.Getenv("AGENT_CLAIM_EVIDENCE") == "true"
}

// LiteCurrentImpactFailuresEnabled adds a materiality rule to the lite
// output contract: a failure, cancellation or concurrency path the merged
// code can reach today is current impact, not a future condition. A prompt
// change, so LITE_CURRENT_IMPACT_FAILURES=true, default off.
func LiteCurrentImpactFailuresEnabled() bool {
	return os.Getenv("LITE_CURRENT_IMPACT_FAILURES") == "true"
}

// LitePrompt reports whether prompt is one of the single-agent shapes that
// inline the diff and run without gates or required checks.
func LitePrompt(prompt string) bool {
	switch prompt {
	case PromptLiteArmA, PromptLiteArmASub, PromptLiteArmAV2, PromptLiteArmAV2Sub, PromptLiteArmAV3, PromptLiteArmAV2Budget:
		return true
	}
	return false
}

// PromptUsesBugMemory reports whether a lite prompt renders the bug-history
// section; the lite profiles turn bug memory on only for those shapes, so the
// v3 control and the legacy prompts keep the library they were measured with.
func PromptUsesBugMemory(prompt string) bool {
	switch prompt {
	case PromptLiteArmA, PromptLiteArmASub, PromptLiteArmAV3:
		return true
	}
	return false
}

// promptFitsProfile keeps the prompt shape inside its pipeline: the full
// profile builds around first-pass claims, the lite profiles around an
// inlined diff, and neither prompt makes sense in the other pipeline.
func promptFitsProfile(profile, prompt string) bool {
	if NormalizeProfile(profile) == ProfileFull {
		return prompt == PromptPipeline
	}
	return LitePrompt(prompt)
}
