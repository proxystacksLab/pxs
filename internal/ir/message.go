package ir

import "time"

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

type StopReason string

const (
	StopEndTurn      StopReason = "end_turn"
	StopToolUse      StopReason = "tool_use"
	StopMaxTokens    StopReason = "max_tokens"
	StopStopSequence StopReason = "stop_sequence"
	StopError        StopReason = "error"
)

// EntryKind classifies immutable append-only records in the SQLite DAG store.
type EntryKind string

const (
	EntryMessage         EntryKind = "message"
	EntryCompactBoundary EntryKind = "compact_boundary"
	EntrySnapshotRef     EntryKind = "snapshot_ref"
	EntryContextEdit     EntryKind = "context_edit"
)

// Message is the canonical conversation message stored in transcript entries.
type Message struct {
	ID         string         `json:"id"`
	Role       Role           `json:"role"`
	Content    []ContentBlock `json:"content"`
	Model      string         `json:"model,omitempty"`
	StopReason StopReason     `json:"stop_reason,omitempty"`
	Usage      Usage          `json:"usage,omitempty"`
	IsMeta     bool           `json:"is_meta,omitempty"` // synthetic reminder/compaction summary
	CreatedAt  time.Time      `json:"created_at"`
}

// NewUserText creates a user message with a single text block.
func NewUserText(id, text string) Message {
	return Message{
		ID:        id,
		Role:      RoleUser,
		Content:   []ContentBlock{TextBlock(text)},
		CreatedAt: time.Now().UTC(),
	}
}

// Clone deep-copies a Message so pipeline stages never race with concurrent TUI readers.
func (m Message) Clone() Message {
	cp := m
	if len(m.Content) > 0 {
		cp.Content = make([]ContentBlock, len(m.Content))
		for i := range m.Content {
			cp.Content[i] = m.Content[i].Clone()
		}
	}
	return cp
}

// ToolUseBlocks extracts all tool_use blocks in declaration order.
func (m Message) ToolUseBlocks() []ContentBlock {
	var out []ContentBlock
	for _, b := range m.Content {
		if b.Type == BlockToolUse {
			out = append(out, b)
		}
	}
	return out
}

// PlainText concatenates all visible text blocks in the message.
func (m Message) PlainText() string {
	var s string
	for _, b := range m.Content {
		if b.Type == BlockText && b.Text != "" {
			if s != "" {
				s += "\n"
			}
			s += b.Text
		}
	}
	return s
}

// Usage tracks token consumption across uncached, cached-read, and cache-creation buckets.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

func (u Usage) TotalInputTokens() int {
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

func (u Usage) CacheHitRatio() float64 {
	total := u.TotalInputTokens()
	if total == 0 {
		return 0
	}
	return float64(u.CacheReadInputTokens) / float64(total)
}

func (u Usage) Add(other Usage) Usage {
	return Usage{
		InputTokens:              u.InputTokens + other.InputTokens,
		OutputTokens:             u.OutputTokens + other.OutputTokens,
		CacheCreationInputTokens: u.CacheCreationInputTokens + other.CacheCreationInputTokens,
		CacheReadInputTokens:     u.CacheReadInputTokens + other.CacheReadInputTokens,
	}
}

// ModelPricing defines per-million-token USD pricing for cost & savings attribution.
type ModelPricing struct {
	InputPerMillion      float64 `json:"input_per_million"`
	OutputPerMillion     float64 `json:"output_per_million"`
	CacheReadPerMillion  float64 `json:"cache_read_per_million"`
	CacheWritePerMillion float64 `json:"cache_write_per_million"`
}

// ReferenceOpusPricing is the uncached frontier flagship baseline ($15/$75 per 1M)
// used to show users transparent real-time savings from ProxyStacks hybrid routing + caching.
var ReferenceOpusPricing = ModelPricing{
	InputPerMillion:      15.0,
	OutputPerMillion:     75.0,
	CacheReadPerMillion:  1.50,
	CacheWritePerMillion: 18.75,
}

// CostBreakdown powers the ProxyStacks TUI savings status bar.
type CostBreakdown struct {
	ActualCostUSD       float64 `json:"actual_cost_usd"`
	BaselineOpusCostUSD float64 `json:"baseline_opus_cost_usd"`
	SavedViaCacheUSD    float64 `json:"saved_via_cache_usd"`
	SavedViaRoutingUSD  float64 `json:"saved_via_routing_usd"`
	RemainingBalanceUSD float64 `json:"remaining_balance_usd"`
}

// ComputeCost calculates actual spend vs. uncached flagship baseline.
func ComputeCost(u Usage, p ModelPricing) CostBreakdown {
	actual := (float64(u.InputTokens)*p.InputPerMillion +
		float64(u.CacheReadInputTokens)*p.CacheReadPerMillion +
		float64(u.CacheCreationInputTokens)*p.CacheWritePerMillion +
		float64(u.OutputTokens)*p.OutputPerMillion) / 1_000_000.0

	uncachedSameModel := (float64(u.TotalInputTokens())*p.InputPerMillion +
		float64(u.OutputTokens)*p.OutputPerMillion) / 1_000_000.0

	baselineOpus := (float64(u.TotalInputTokens())*ReferenceOpusPricing.InputPerMillion +
		float64(u.OutputTokens)*ReferenceOpusPricing.OutputPerMillion) / 1_000_000.0

	savedCache := uncachedSameModel - actual
	if savedCache < 0 {
		savedCache = 0
	}
	savedRouting := baselineOpus - uncachedSameModel
	if savedRouting < 0 {
		savedRouting = 0
	}
	return CostBreakdown{
		ActualCostUSD:       actual,
		BaselineOpusCostUSD: baselineOpus,
		SavedViaCacheUSD:    savedCache,
		SavedViaRoutingUSD:  savedRouting,
	}
}

func (c CostBreakdown) TotalSavedUSD() float64 {
	s := c.BaselineOpusCostUSD - c.ActualCostUSD
	if s < 0 {
		return 0
	}
	return s
}

func (c CostBreakdown) SavedPercent() float64 {
	if c.BaselineOpusCostUSD <= 0 {
		return 0
	}
	pct := (c.TotalSavedUSD() / c.BaselineOpusCostUSD) * 100.0
	if pct < 0 {
		return 0
	}
	if pct > 99.9 {
		return 99.9
	}
	return pct
}
