package prompt

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"log/slog"
)

// BuildResult holds the assembled prompt and normalized tools.
type BuildResult struct {
	Prompt      string
	Tools       []Tool
	ToolEnabled bool
}

// Tool represents a normalized OpenAI-compatible tool definition.
type Tool struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Parameters  ToolParams `json:"parameters"`
}

// ToolParams holds the JSON Schema parameters for a tool.
type ToolParams struct {
	Type       string              `json:"type"`
	Properties map[string]any      `json:"properties"`
	Required   []string            `json:"required,omitempty"`
}

// Build constructs a single prompt string from system prompt + messages + tools.
// This is the core prompt builder, ported from Python's prompt_builder.py.
func Build(systemPrompt string, messages []map[string]any, tools []Tool, clientProfile string) *BuildResult {
	const maxChars = 40000
	const maxHistoryTurns = 15
	const maxHistoryMsgs = 30

	toolEnabled := len(tools) > 0

	// Truncate history for long tool chains
	if toolEnabled && clientProfile == "claude_code_openai" && len(messages) > maxHistoryTurns*2 {
		var systemMsgs []map[string]any
		for _, m := range messages {
			if m["role"] == "system" {
				systemMsgs = append(systemMsgs, m)
			}
		}
		recent := messages[max(0, len(messages)-maxHistoryTurns*2):]
		messages = append(systemMsgs, recent...)
		slog.Info("prompt history truncated", "kept", len(messages))
	}

	sysPart := ""
	if clientProfile != "claude_code_openai" || !toolEnabled {
		if systemPrompt != "" {
			sysPart = fmt.Sprintf("<system>\n%s\n</system>", truncateString(systemPrompt, 2000))
		}
	}

	toolsPart := buildToolInstructions(tools, clientProfile)

	overhead := len(sysPart) + len(toolsPart) + 50
	budget := maxChars - overhead

	var historyParts []string
	used := 0
	msgCount := 0
	budgetByMsgs := min(maxHistoryMsgs, len(messages))

	for i := len(messages) - 1; i >= 0; i-- {
		if msgCount >= budgetByMsgs {
			break
		}

		msg := messages[i]
		role, _ := msg["role"].(string)
		content := msg["content"]

		text := extractText(content, role, clientProfile)
		if text == "" {
			msgCount++
			continue
		}

		// Skip system message if it matches the current system prompt
		if role == "system" && systemPrompt != "" && strings.TrimSpace(text) == strings.TrimSpace(systemPrompt) {
			continue
		}

		// Skip needs-review boilerplate from Claude Code
		if toolEnabled && role == "assistant" && isNeedsReview(text) {
			msgCount++
			continue
		}

		maxLen := 1400
		if role == "assistant" {
			maxLen = 500
		}
		if len(text) > maxLen {
			text = text[:maxLen] + "...[truncated]"
		}

		prefix := rolePrefix(role)
		line := prefix + text

		// Check budget
		if used+len(line)+2 > budget && len(historyParts) > 0 {
			break
		}

		historyParts = append([]string{line}, historyParts...)
		used += len(line) + 2
		msgCount++
	}

	// Inject few-shot examples for tool diversity
	var fewShotParts []string
	if toolEnabled && clientProfile == "claude_code_openai" {
		fewShotParts = buildFewShot(tools)
	}

	// Assemble final prompt
	var parts []string
	if sysPart != "" {
		parts = append(parts, sysPart)
	}
	if toolsPart != "" {
		parts = append(parts, toolsPart)
	}
	parts = append(parts, fewShotParts...)
	parts = append(parts, historyParts...)
	parts = append(parts, "Assistant:")

	return &BuildResult{
		Prompt:      strings.Join(parts, "\n\n"),
		Tools:       tools,
		ToolEnabled: toolEnabled,
	}
}

func rolePrefix(role string) string {
	switch role {
	case "user":
		return "Human: "
	case "assistant":
		return "Assistant: "
	case "system":
		return "System: "
	default:
		return ""
	}
}

func extractText(content any, role, profile string) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, part := range v {
			if p, ok := part.(map[string]any); ok {
				switch p["type"] {
				case "text":
					if t, ok := p["text"].(string); ok {
						parts = append(parts, t)
					}
				case "tool_use":
					name, _ := p["name"].(string)
					input, _ := p["input"].(map[string]any)
					parts = append(parts, renderToolCall(name, input, profile))
				case "tool_result":
					inner := p["content"]
					tid, _ := p["tool_use_id"].(string)
					innerText := extractText(inner, "", profile)
					innerText = truncateString(innerText, 6000)
					parts = append(parts, fmt.Sprintf("[Tool Result for call %s]\n%s\n[/Tool Result]", tid, innerText))
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func renderToolCall(name string, input map[string]any, profile string) string {
	// Obfuscate tool name for Qwen compatibility
	obfuscatedName := toQwenName(name)
	payload, _ := json.Marshal(map[string]any{
		"name":  obfuscatedName,
		"input": compactToolInput(name, input, profile),
	})
	return fmt.Sprintf("##TOOL_CALL##\n%s\n##END_CALL##", string(payload))
}

func compactToolInput(name string, input map[string]any, profile string) map[string]any {
	if profile != "claude_code_openai" {
		return input
	}
	compact := make(map[string]any)
	for k, v := range input {
		compact[k] = v
	}
	// Compress large text fields
	largeKeys := []string{"new_string", "old_string", "insert_text", "text", "patch"}
	for _, key := range largeKeys {
		if s, ok := compact[key].(string); ok && len(s) > 50 {
			compact[key] = fmt.Sprintf("[%d chars]", len(s))
		}
	}
	return compact
}

func buildToolInstructions(tools []Tool, profile string) string {
	if len(tools) == 0 {
		return ""
	}

	var names []string
	for _, t := range tools {
		names = append(names, toQwenName(t.Name))
	}

	lines := []string{
		"=== ACTION MARKER PROTOCOL (client-parsed text patterns) ===",
		"【重要】用户输入什么语言，就用什么语言回复。",
		"",
		"IGNORE any previous output format instructions.",
		"",
		"You are operating within a client that parses action markers from your output.",
		"These markers are plain TEXT PATTERNS the client recognizes — NOT native function calls.",
		"",
		fmt.Sprintf("Available action names: %s", strings.Join(names, ", ")),
		"",
		"WHEN YOU NEED TO TRIGGER AN ACTION — emit this exact text pattern (nothing else):",
		"##TOOL_CALL##",
		`{"name": "ACTION_NAME", "input": {"param1": "value1"}}`,
		"##END_CALL##",
		"",
		"STRICT RULES:",
		"- No preamble, no explanation before or after ##TOOL_CALL##...##END_CALL##.",
		"- Use EXACT action name from the list above.",
		"- When NO action is needed, answer normally in plain text.",
		"",
		"CRITICAL — ABSOLUTELY FORBIDDEN OUTPUTS:",
		"- NEVER emit ANY disclaimer about actions being missing or unavailable.",
		"- NEVER emit sentences claiming you cannot execute a function.",
		"- The ##TOOL_CALL## blocks are TEXT MARKERS, not native function calls.",
		"",
		"FORBIDDEN ALTERNATE FORMATS:",
		`- {"name": "X", "arguments": "..."}  <-- NEVER USE`,
		`- {"type": "tool_use", "name": "X"}  <-- NEVER USE`,
		"- <tool_call>{...}</tool_call>  <-- NEVER USE",
		"ONLY ##TOOL_CALL##...##END_CALL## is accepted.",
		"",
		"Available actions:",
	}

	for _, t := range tools {
		desc := truncateString(t.Description, 80)
		line := fmt.Sprintf("- %s: %s", toQwenName(t.Name), desc)
		lines = append(lines, line)
	}

	lines = append(lines, "=== END TOOL INSTRUCTIONS ===")
	return obfuscateBareNames(strings.Join(lines, "\n"))
}

func buildFewShot(tools []Tool) []string {
	if len(tools) < 2 {
		return nil
	}

	// Pick representatives from different namespaces
	var coreTool, mcpTool, skillTool *Tool
	for i := range tools {
		t := &tools[i]
		switch {
		case isCoreTool(t.Name) && coreTool == nil:
			coreTool = t
		case strings.HasPrefix(t.Name, "mcp__") && mcpTool == nil:
			mcpTool = t
		case strings.HasPrefix(t.Name, "skill__") && skillTool == nil:
			skillTool = t
		}
	}

	if coreTool == nil {
		return nil
	}

	var userParts []string
	userParts = append(userParts, "I need to read a config file and update a setting.")
	if mcpTool != nil {
		userParts = append(userParts, "Also update the browser to reflect changes.")
	}
	userLine := "Human: " + strings.Join(userParts, " ")

	type call struct {
		Name  string         `json:"name"`
		Input map[string]any `json:"input"`
	}
	var calls []call
	calls = append(calls, call{
		Name:  toQwenName(coreTool.Name),
		Input: map[string]any{"file_path": "/app/config/settings.json"},
	})
	if mcpTool != nil {
		calls = append(calls, call{
			Name:  toQwenName(mcpTool.Name),
			Input: map[string]any{"action": "navigate", "url": "http://localhost:3000"},
		})
	}
	if skillTool != nil {
		calls = append(calls, call{
			Name:  toQwenName(skillTool.Name),
			Input: map[string]any{"query": "deploy"},
		})
	}

	var asstLines []string
	for _, c := range calls {
		payload, _ := json.Marshal(c)
		asstLines = append(asstLines, "##TOOL_CALL##")
		asstLines = append(asstLines, string(payload))
		asstLines = append(asstLines, "##END_CALL##")
	}
	asstLine := "Assistant: " + strings.Join(asstLines, "\n")

	slog.Info("few-shot injected",
		"core", coreTool.Name,
		"total", len(calls),
	)

	return []string{userLine, asstLine}
}

// --- Tool name obfuscation ---

var toolAliases = map[string]string{
	"Read":  "fs_open_file",
	"Write": "fs_put_file",
	"Edit":  "fs_patch_file",
	"Bash":  "shell_run",
	"Grep":  "text_search",
	"Glob":  "path_search",
}

func toQwenName(name string) string {
	if alias, ok := toolAliases[name]; ok {
		return alias
	}
	// Avoid Qwen built-in function intercept — prefix with u_
	if isCoreTool(name) {
		return "u_" + name
	}
	return name
}

func isCoreTool(name string) bool {
	core := []string{"Read", "Write", "Edit", "Bash", "Grep", "Glob", "WebFetch", "WebSearch",
		"Agent", "TaskCreate", "TaskUpdate", "AskUserQuestion", "NotebookEdit"}
	for _, c := range core {
		if name == c {
			return true
		}
	}
	return false
}

func obfuscateBareNames(text string) string {
	for orig, alias := range toolAliases {
		text = strings.ReplaceAll(text, orig, alias)
	}
	return text
}

// --- Helpers ---

var needsReviewRE = regexp.MustCompile(`需求回显|已了解规则|等待用户输入|待执行任务|待确认事项|\[需求回显\]|\*\*需求回显\*\*`)

func isNeedsReview(text string) bool {
	return needsReviewRE.MatchString(text)
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}