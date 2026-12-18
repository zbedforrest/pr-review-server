package spanflame

import "pr-review-server/pkg/reviewer/payload"

type SidecarFile struct {
	Owner     string                 `json:"owner"`
	Repo      string                 `json:"repo"`
	PRNumber  int                    `json:"pr_number"`
	CommitSHA string                 `json:"commit_sha"`
	ReviewRun *payload.ReviewRunInfo `json:"review_run,omitempty"`
	Spans     []payload.Span         `json:"spans"`
}

type ValueEntry struct {
	Group   string  `json:"group,omitempty"`
	Sidecar string  `json:"sidecar"`
	SpanID  string  `json:"span_id"`
	Found   float64 `json:"found"`
	Posted  float64 `json:"posted"`
	Lost    float64 `json:"lost"`
}

type Report struct {
	Title     string        `json:"title"`
	HasValues bool          `json:"has_values"`
	Groups    []GroupReport `json:"groups"`
	Diff      *DiffReport   `json:"diff,omitempty"`
}

type GroupReport struct {
	Label        string       `json:"label"`
	SidecarCount int          `json:"sidecar_count"`
	Headline     Headline     `json:"headline"`
	Aggregate    *TreeView    `json:"aggregate"`
	Reviews      []ReviewView `json:"reviews"`
}

type Headline struct {
	Reviews             int      `json:"reviews"`
	MeanSeconds         float64  `json:"mean_seconds"`
	MeanDollars         float64  `json:"mean_dollars"`
	MeanInputTokens     float64  `json:"mean_input_tokens"`
	MeanOutputTokens    float64  `json:"mean_output_tokens"`
	MeanReasoningTokens float64  `json:"mean_reasoning_tokens"`
	TotalSeconds        float64  `json:"total_seconds"`
	TotalDollars        float64  `json:"total_dollars"`
	MeanFound           float64  `json:"mean_found,omitempty"`
	MeanPosted          float64  `json:"mean_posted,omitempty"`
	MeanLost            float64  `json:"mean_lost,omitempty"`
	TotalFound          float64  `json:"total_found,omitempty"`
	TotalPosted         float64  `json:"total_posted,omitempty"`
	TotalLost           float64  `json:"total_lost,omitempty"`
	DollarsPerPosted    *float64 `json:"dollars_per_posted,omitempty"`
	SecondsPerPosted    *float64 `json:"seconds_per_posted,omitempty"`
}

type ReviewView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Owner     string    `json:"owner,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	PRNumber  int       `json:"pr_number,omitempty"`
	CommitSHA string    `json:"commit_sha,omitempty"`
	RunID     string    `json:"run_id,omitempty"`
	Profile   string    `json:"profile,omitempty"`
	Headline  Headline  `json:"headline"`
	Tree      *TreeView `json:"tree"`
}

type TreeView struct {
	TotalSeconds         float64 `json:"total_seconds"`
	SpanEndSec           float64 `json:"span_end_sec"`
	TotalDollars         float64 `json:"total_dollars"`
	TotalInputTokens     float64 `json:"total_input_tokens"`
	TotalOutputTokens    float64 `json:"total_output_tokens"`
	TotalReasoningTokens float64 `json:"total_reasoning_tokens"`
	TotalFound           float64 `json:"total_found,omitempty"`
	TotalPosted          float64 `json:"total_posted,omitempty"`
	TotalLost            float64 `json:"total_lost,omitempty"`
	SecondsRows          int     `json:"seconds_rows"`
	MaxDepth             int     `json:"max_depth"`
	Nodes                []Node  `json:"nodes"`
}

type Node struct {
	ID                  string   `json:"id"`
	ParentID            string   `json:"parent_id,omitempty"`
	Key                 string   `json:"key"`
	Label               string   `json:"label"`
	Stage               string   `json:"stage,omitempty"`
	Kind                string   `json:"kind,omitempty"`
	Invocation          int      `json:"invocation,omitempty"`
	Attempt             int      `json:"attempt,omitempty"`
	Status              string   `json:"status,omitempty"`
	Model               string   `json:"model,omitempty"`
	ToolName            string   `json:"tool_name,omitempty"`
	Command             string   `json:"command,omitempty"`
	OutputBytes         int      `json:"output_bytes,omitempty"`
	ExitCode            *int     `json:"exit_code,omitempty"`
	Depth               int      `json:"depth"`
	Lane                int      `json:"lane"`
	SecondsRow          int      `json:"seconds_row"`
	SubtreeRows         int      `json:"subtree_rows"`
	StartSec            float64  `json:"start_sec"`
	EndSec              float64  `json:"end_sec"`
	DurationSec         float64  `json:"duration_sec"`
	Dollars             float64  `json:"dollars"`
	SelfDollars         float64  `json:"self_dollars"`
	InputTokens         float64  `json:"input_tokens"`
	SelfInputTokens     float64  `json:"self_input_tokens"`
	CacheReadTokens     float64  `json:"cache_read_tokens,omitempty"`
	SelfCacheReadTokens float64  `json:"self_cache_read_tokens,omitempty"`
	OutputTokens        float64  `json:"output_tokens"`
	SelfOutputTokens    float64  `json:"self_output_tokens"`
	ReasoningTokens     float64  `json:"reasoning_tokens"`
	SelfReasoningTokens float64  `json:"self_reasoning_tokens"`
	ToolCalls           float64  `json:"tool_calls,omitempty"`
	SelfToolCalls       float64  `json:"self_tool_calls,omitempty"`
	Found               float64  `json:"found,omitempty"`
	Posted              float64  `json:"posted,omitempty"`
	Lost                float64  `json:"lost,omitempty"`
	SelfFound           float64  `json:"self_found,omitempty"`
	SelfPosted          float64  `json:"self_posted,omitempty"`
	SelfLost            float64  `json:"self_lost,omitempty"`
	FoundPerDollar      *float64 `json:"found_per_dollar,omitempty"`
	FoundPerSecond      *float64 `json:"found_per_second,omitempty"`
	ShareLost           *float64 `json:"share_lost,omitempty"`
	IsDownstream        bool     `json:"is_downstream,omitempty"`
	Count               int      `json:"count"`
	GroupSize           int      `json:"group_size"`
}

type DiffReport struct {
	BaseLabel    string      `json:"base_label"`
	CompareLabel string      `json:"compare_label"`
	Total        StageDiff   `json:"total"`
	Stages       []StageDiff `json:"stages"`
}

type StageDiff struct {
	Stage                  string   `json:"stage"`
	BaseSeconds            float64  `json:"base_seconds"`
	CompareSeconds         float64  `json:"compare_seconds"`
	DeltaSeconds           float64  `json:"delta_seconds"`
	PctSeconds             *float64 `json:"pct_seconds,omitempty"`
	BaseDollars            float64  `json:"base_dollars"`
	CompareDollars         float64  `json:"compare_dollars"`
	DeltaDollars           float64  `json:"delta_dollars"`
	PctDollars             *float64 `json:"pct_dollars,omitempty"`
	BaseInputTokens        float64  `json:"base_input_tokens"`
	CompareInputTokens     float64  `json:"compare_input_tokens"`
	DeltaInputTokens       float64  `json:"delta_input_tokens"`
	BaseOutputTokens       float64  `json:"base_output_tokens"`
	CompareOutputTokens    float64  `json:"compare_output_tokens"`
	DeltaOutputTokens      float64  `json:"delta_output_tokens"`
	BaseReasoningTokens    float64  `json:"base_reasoning_tokens"`
	CompareReasoningTokens float64  `json:"compare_reasoning_tokens"`
	DeltaReasoningTokens   float64  `json:"delta_reasoning_tokens"`
	BaseFound              float64  `json:"base_found,omitempty"`
	CompareFound           float64  `json:"compare_found,omitempty"`
	DeltaFound             float64  `json:"delta_found,omitempty"`
	BasePosted             float64  `json:"base_posted,omitempty"`
	ComparePosted          float64  `json:"compare_posted,omitempty"`
	DeltaPosted            float64  `json:"delta_posted,omitempty"`
	BaseLost               float64  `json:"base_lost,omitempty"`
	CompareLost            float64  `json:"compare_lost,omitempty"`
	DeltaLost              float64  `json:"delta_lost,omitempty"`
}
