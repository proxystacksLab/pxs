package ir

import "encoding/json"

// BlockType enumerates canonical Anthropic-superset content block kinds.
// Using Anthropic's rich block model as the internal IR guarantees lossless
// preservation of thinking signatures, cache breakpoints, and tool pairings
// even when dynamically routing turns across Anthropic, OpenAI, and open-weight models.
type BlockType string

const (
	BlockText             BlockType = "text"
	BlockThinking         BlockType = "thinking"
	BlockRedactedThinking BlockType = "redacted_thinking"
	BlockToolUse          BlockType = "tool_use"
	BlockToolResult       BlockType = "tool_result"
	BlockImage            BlockType = "image"
)

// CacheControl marks an ephemeral prompt-cache breakpoint on a block or tool definition.
type CacheControl struct {
	Type string `json:"type"`          // "ephemeral"
	TTL  string `json:"ttl,omitempty"` // optional "5m" or "1h"
}

// EphemeralCache returns the standard cache breakpoint marker.
func EphemeralCache() *CacheControl {
	return &CacheControl{Type: "ephemeral"}
}

// ContentBlock is a tagged union representing one atomic unit inside a Message.
type ContentBlock struct {
	Type         BlockType       `json:"type"`
	Text         string          `json:"text,omitempty"`
	Thinking     string          `json:"thinking,omitempty"`
	Signature    string          `json:"signature,omitempty"`
	Data         string          `json:"data,omitempty"` // redacted_thinking or base64 image payload
	MediaType    string          `json:"media_type,omitempty"`
	ID           string          `json:"id,omitempty"`   // tool_use id
	Name         string          `json:"name,omitempty"` // tool name
	Input        json.RawMessage `json:"input,omitempty"`
	ToolUseID    string          `json:"tool_use_id,omitempty"` // tool_result target id
	Content      []ContentBlock  `json:"content,omitempty"`     // nested blocks inside tool_result
	IsError      bool            `json:"is_error,omitempty"`
	CacheControl *CacheControl   `json:"cache_control,omitempty"`
}

// TextBlock constructs a plain text content block.
func TextBlock(text string) ContentBlock {
	return ContentBlock{Type: BlockText, Text: text}
}

// ThinkingBlock constructs a reasoning block with cryptographic signature intact.
func ThinkingBlock(thinking, signature string) ContentBlock {
	return ContentBlock{Type: BlockThinking, Thinking: thinking, Signature: signature}
}

// ToolUse constructs a tool invocation block.
func ToolUse(id, name string, input json.RawMessage) ContentBlock {
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	return ContentBlock{
		Type:  BlockToolUse,
		ID:    id,
		Name:  name,
		Input: append(json.RawMessage(nil), input...),
	}
}

// ToolResult constructs a tool result block paired to toolUseID.
func ToolResult(toolUseID, output string, isError bool) ContentBlock {
	return ContentBlock{
		Type:      BlockToolResult,
		ToolUseID: toolUseID,
		IsError:   isError,
		Content:   []ContentBlock{{Type: BlockText, Text: output}},
	}
}

func ImageBlock(mediaType, base64Data string) ContentBlock {
	return ContentBlock{Type: BlockImage, MediaType: mediaType, Data: base64Data}
}

func ToolResultWithBlocks(toolUseID string, blocks []ContentBlock, isError bool) ContentBlock {
	var cp []ContentBlock
	if len(blocks) > 0 {
		cp = make([]ContentBlock, len(blocks))
		for i := range blocks {
			cp[i] = blocks[i].Clone()
		}
	}
	return ContentBlock{Type: BlockToolResult, ToolUseID: toolUseID, IsError: isError, Content: cp}
}

// ResultText flattens the text inside a tool_result block.
func (b ContentBlock) ResultText() string {
	if b.Text != "" {
		return b.Text
	}
	if len(b.Content) == 1 && b.Content[0].Type == BlockText {
		return b.Content[0].Text
	}
	var out string
	for i, c := range b.Content {
		if c.Type == BlockText {
			if i > 0 && out != "" {
				out += "\n"
			}
			out += c.Text
		}
	}
	return out
}

// Clone returns a deep copy so query-pipeline projections (budgeting, microcompact,
// cache breakpoint tagging) never mutate live UI/store slices.
func (b ContentBlock) Clone() ContentBlock {
	cp := b
	if b.Input != nil {
		cp.Input = append(json.RawMessage(nil), b.Input...)
	}
	if b.CacheControl != nil {
		cc := *b.CacheControl
		cp.CacheControl = &cc
	}
	if len(b.Content) > 0 {
		cp.Content = make([]ContentBlock, len(b.Content))
		for i := range b.Content {
			cp.Content[i] = b.Content[i].Clone()
		}
	}
	return cp
}
