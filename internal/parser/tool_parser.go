package parser

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"log/slog"

	"github.com/laohuy/qwen2api-go/internal/prompt"
)

// ToolCall represents a parsed tool call.
type ToolCall struct {
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

// ParseResult holds the parsed content blocks and stop reason.
type ParseResult struct {
	Blocks     []ContentBlock `json:"blocks"`
	StopReason string         `json:"stop_reason"` // "tool_use" or "end_turn"
}

// ContentBlock represents either text or a tool call.
type ContentBlock struct {
	Type string `json:"type"` // "text" or "tool_use"
	Text string `json:"text,omitempty"`
	ToolCall *ToolCall `json:"tool_use,omitempty"`
}

// Parse attempts to extract tool calls from the model's answer text.
// Ported from Python's tool_parser.py.
func Parse(answer string, tools []prompt.Tool) *ParseResult {
	if len(tools) == 0 {
		return &ParseResult{
			Blocks:     []ContentBlock{{Type: "text", Text: answer}},
			StopReason: "end_turn",
		}
	}

	toolNames := make(map[string]bool)
	for _, t := range tools {
		toolNames[t.Name] = true
		// Also accept Qwen-obfuscated names
		if alias := toQwenName(t.Name); alias != t.Name {
			toolNames[alias] = true
		}
	}

	logger := slog.With("answer_len", len(answer))

	// Normalize: handle fragmented tool calls
	normalized := normalizeToolCall(answer)

	// Try ##TOOL_CALL## ... ##END_CALL## format
	if blocks, ok := parseToolCallBlocks(normalized, toolNames); ok && len(blocks) > 0 {
		firstTool := blocks[0].ToolCall
		if firstTool != nil {
			logger.Info("tool call parsed via ##TOOL_CALL## format",
				"tool", firstTool.Name,
			)
		}
		return &ParseResult{Blocks: blocks, StopReason: "tool_use"}
	}

	// Try <tool_call>...</tool_call> XML format
	if blocks, ok := parseXMLToolCall(normalized, toolNames); ok && len(blocks) > 0 {
		firstTool := blocks[0].ToolCall
		if firstTool != nil {
			logger.Info("tool call parsed via <tool_call> format",
				"tool", firstTool.Name,
			)
		}
		return &ParseResult{Blocks: blocks, StopReason: "tool_use"}
	}

	// Try raw JSON tool_use object
	if blocks, ok := parseJSONToolUse(normalized, toolNames); ok && len(blocks) > 0 {
		firstTool := blocks[0].ToolCall
		if firstTool != nil {
			logger.Info("tool call parsed via raw JSON format",
				"tool", firstTool.Name,
			)
		}
		return &ParseResult{Blocks: blocks, StopReason: "tool_use"}
	}

	// No tool call found — return as plain text
	logger.Debug("no tool call detected, returning plain text")
	return &ParseResult{
		Blocks:     []ContentBlock{{Type: "text", Text: answer}},
		StopReason: "end_turn",
	}
}

// toolCallBlockRE matches ##TOOL_CALL##\n{...}\n##END_CALL##
var toolCallBlockRE = regexp.MustCompile(`##TOOL_CALL##\s*(\{[\s\S]*?\})\s*##END_CALL##`)

func parseToolCallBlocks(text string, toolNames map[string]bool) ([]ContentBlock, bool) {
	matches := toolCallBlockRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil, false
	}

	var blocks []ContentBlock
	lastEnd := 0

	for _, match := range matches {
		// Text before the tool call
		if match[0] > lastEnd {
			prefix := strings.TrimSpace(text[lastEnd:match[0]])
			if prefix != "" {
				blocks = append(blocks, ContentBlock{Type: "text", Text: prefix})
			}
		}

		// Parse the JSON body
		jsonStr := text[match[2]:match[3]]
		var obj struct {
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		}
		if err := json.Unmarshal([]byte(jsonStr), &obj); err != nil {
			slog.Warn("failed to parse tool call JSON", "json", jsonStr[:min(100, len(jsonStr))], "error", err)
			return nil, false
		}

		// Validate tool name
		normalizedName := normalizeToolName(obj.Name, toolNames)
		if !toolNames[obj.Name] && !toolNames[normalizedName] {
			slog.Warn("tool name not recognized", "name", obj.Name, "known", toolNames)
			return nil, false
		}

		// De-obfuscate
		clientName := fromQwenName(obj.Name)

		blocks = append(blocks, ContentBlock{
			Type: "tool_use",
			ToolCall: &ToolCall{
				ID:    fmt.Sprintf("toolu_%s", randomHex(8)),
				Name:  clientName,
				Input: obj.Input,
			},
		})

		lastEnd = match[1]
	}

	return blocks, len(blocks) > 0
}

// xmlToolCallRE matches <tool_call>...</tool_call>
var xmlToolCallRE = regexp.MustCompile(`<tool_call>\s*(\{[\s\S]*?\})\s*</tool_call>`)

func parseXMLToolCall(text string, toolNames map[string]bool) ([]ContentBlock, bool) {
	match := xmlToolCallRE.FindStringSubmatchIndex(text)
	if match == nil {
		return nil, false
	}

	var blocks []ContentBlock

	// Text before
	if match[0] > 0 {
		prefix := strings.TrimSpace(text[:match[0]])
		if prefix != "" {
			blocks = append(blocks, ContentBlock{Type: "text", Text: prefix})
		}
	}

	jsonStr := text[match[2]:match[3]]
	var obj struct {
		Name  string         `json:"name"`
		Input map[string]any `json:"input"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &obj); err != nil {
		return nil, false
	}

	normalizedName := normalizeToolName(obj.Name, toolNames)
	if !toolNames[obj.Name] && !toolNames[normalizedName] {
		return nil, false
	}

	clientName := fromQwenName(obj.Name)
	blocks = append(blocks, ContentBlock{
		Type: "tool_use",
		ToolCall: &ToolCall{
			ID:    fmt.Sprintf("toolu_%s", randomHex(8)),
			Name:  clientName,
			Input: obj.Input,
		},
	})

	return blocks, true
}

func parseJSONToolUse(text string, toolNames map[string]bool) ([]ContentBlock, bool) {
	// Try to find a JSON object with type: tool_use
	start := strings.Index(text, `{"type":"tool_use"`)
	if start == -1 {
		start = strings.Index(text, `{"name":`)
		if start == -1 {
			return nil, false
		}
	}

	// Find matching closing brace
	depth := 0
	end := -1
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				end = i + 1
				break
			}
		}
		if end >= 0 {
			break
		}
	}

	if end < 0 {
		return nil, false
	}

	jsonStr := text[start:end]
	var obj struct {
		Name  string         `json:"name"`
		Input map[string]any `json:"input"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &obj); err != nil {
		return nil, false
	}

	if obj.Name == "" {
		return nil, false
	}

	normalizedName := normalizeToolName(obj.Name, toolNames)
	if !toolNames[obj.Name] && !toolNames[normalizedName] {
		return nil, false
	}

	var blocks []ContentBlock
	if start > 0 {
		prefix := strings.TrimSpace(text[:start])
		if prefix != "" {
			blocks = append(blocks, ContentBlock{Type: "text", Text: prefix})
		}
	}

	clientName := fromQwenName(obj.Name)
	blocks = append(blocks, ContentBlock{
		Type: "tool_use",
		ToolCall: &ToolCall{
			ID:    fmt.Sprintf("toolu_%s", randomHex(8)),
			Name:  clientName,
			Input: obj.Input,
		},
	})

	return blocks, true
}

// normalizeToolCall cleans up fragmented/malformed tool call text.
func normalizeToolCall(answer string) string {
	text := strings.TrimSpace(answer)

	// Fix common malformations
	text = strings.ReplaceAll(text, "TOOL_CALL##", "##TOOL_CALL##")
	text = strings.ReplaceAll(text, "END_CALL##", "##END_CALL##")

	return text
}

// Tool name obfuscation maps
var toolAliases = map[string]string{
	"Read":   "fs_open_file",
	"Write":  "fs_put_file",
	"Edit":   "fs_patch_file",
	"Bash":   "shell_run",
	"Grep":   "text_search",
	"Glob":   "path_search",
}

var reverseAliases map[string]string

func init() {
	reverseAliases = make(map[string]string, len(toolAliases))
	for k, v := range toolAliases {
		reverseAliases[v] = k
	}
}

func toQwenName(name string) string {
	if alias, ok := toolAliases[name]; ok {
		return alias
	}
	return name
}

func fromQwenName(name string) string {
	if orig, ok := reverseAliases[name]; ok {
		return orig
	}
	return name
}

func normalizeToolName(name string, toolNames map[string]bool) string {
	if toolNames[name] {
		return name
	}
	lower := strings.ToLower(name)
	for tn := range toolNames {
		if strings.ToLower(tn) == lower {
			return tn
		}
	}
	return name
}

func randomHex(n int) string {
	const hexChars = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = hexChars[i%len(hexChars)]
	}
	return string(b)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}