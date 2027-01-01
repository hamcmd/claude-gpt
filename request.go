package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type object = map[string]any

type messagesRequest struct {
	Model     string    `json:"model"`
	System    blocks    `json:"system"`
	Messages  []message `json:"messages"`
	Tools     []tool    `json:"tools"`
	MaxTokens int       `json:"max_tokens"`
	Stream    bool      `json:"stream"`
	Stop      []string  `json:"stop_sequences"`
	Thread    struct {
		Type string `json:"type"`
	} `json:"thread"`
	ToolChoice *struct {
		Type            string `json:"type"`
		Name            string `json:"name"`
		DisableParallel bool   `json:"disable_parallel_tool_use"`
	} `json:"tool_choice"`
	Thinking *struct {
		Type string `json:"type"`
	} `json:"thinking"`
	OutputConfig *struct {
		Effort string `json:"effort"`
		Format *struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	} `json:"output_config"`
}

type message struct {
	Role    string `json:"role"`
	Content blocks `json:"content"`
}

type tool struct {
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	DeferLoading bool            `json:"defer_loading"`
	Allowed      []string        `json:"allowed_domains"`
	Blocked      []string        `json:"blocked_domains"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	ToolName  string          `json:"tool_name"`
	IsError   bool            `json:"is_error"`
	Signature string          `json:"signature"`
	Title     string          `json:"title"`
	Content   blocks          `json:"content"`
	Source    *source         `json:"source"`
	Tool      *struct {
		Name       string `json:"name"`
		ToolName   string `json:"tool_name"`
		Definition *tool  `json:"definition"`
	} `json:"tool"`
}

type source struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

// UnmarshalJSON tolerates search results, whose source is a plain string.
func (s *source) UnmarshalJSON(data []byte) error {
	if data[0] != '{' {
		return nil
	}
	type plain source
	return json.Unmarshal(data, (*plain)(s))
}

// blocks accepts both forms Anthropic allows: a plain string or a list of blocks.
type blocks []block

func (b *blocks) UnmarshalJSON(data []byte) error {
	switch data = bytes.TrimSpace(data); data[0] {
	case '"':
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		*b = blocks{{Type: "text", Text: text}}
		return nil
	case '[':
		return json.Unmarshal(data, (*[]block)(b))
	case '{':
		var single block
		if err := json.Unmarshal(data, &single); err != nil {
			return err
		}
		*b = blocks{single}
		return nil
	default:
		*b = nil
		return nil
	}
}

// signaturePrefix marks thinking signatures that carry OpenAI's encrypted
// reasoning, so reasoning survives across turns. Claude's own are ignored.
const signaturePrefix = "openai:"

func encodeReasoning(encrypted string) string {
	return signaturePrefix + base64.StdEncoding.EncodeToString([]byte(encrypted))
}

func decodeReasoning(signature string) (string, bool) {
	encoded, ok := strings.CutPrefix(signature, signaturePrefix)
	if !ok {
		return "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	return string(decoded), err == nil && len(decoded) > 0
}

func convertRequest(request messagesRequest, sessionID string) object {
	body := object{
		"model":             request.Model,
		"input":             convertMessages(request),
		"stream":            true,
		"store":             false,
		"max_output_tokens": max(request.MaxTokens, 16),
	}
	if sessionID != "" {
		body["prompt_cache_key"] = sessionID
	}

	reasoning := object{"summary": "auto"}
	if request.OutputConfig != nil && request.OutputConfig.Effort != "" {
		reasoning["effort"] = request.OutputConfig.Effort
	} else if request.Thinking == nil || request.Thinking.Type == "disabled" {
		reasoning["effort"] = "low"
	}
	body["reasoning"] = reasoning

	if request.OutputConfig != nil && request.OutputConfig.Format != nil {
		body["text"] = object{"format": object{
			"type": "json_schema", "name": "output", "schema": request.OutputConfig.Format.Schema, "strict": false,
		}}
	}

	if slices.ContainsFunc(request.Tools, isWebSearch) {
		body["include"] = []string{"web_search_call.action.sources"}
	}
	tools := convertTools(request.Tools)
	if len(tools) == 0 {
		return body
	}
	body["tools"] = tools
	if choice := request.ToolChoice; choice != nil {
		body["parallel_tool_calls"] = !choice.DisableParallel
		switch choice.Type {
		case "any":
			body["tool_choice"] = "required"
		case "none":
			body["tool_choice"] = "none"
		case "tool":
			body["tool_choice"] = object{"type": "function", "name": choice.Name}
			for _, tool := range request.Tools {
				if tool.Name == choice.Name && isWebSearch(tool) {
					body["tool_choice"] = object{"type": "web_search"}
				}
			}
		}
	}
	return body
}

// shapeForPlan fits a request to what OpenAI accepts from a ChatGPT plan: no output
// limit, and functions listed in the input instead of at the top.
func shapeForPlan(body object) {
	delete(body, "max_output_tokens")
	tools, _ := body["tools"].([]object)
	functions, others := []object{}, []object{}
	for _, tool := range tools {
		if tool["type"] == "function" {
			functions = append(functions, tool)
		} else {
			others = append(others, tool)
		}
	}
	if len(functions) > 0 {
		first := object{"type": "additional_tools", "role": "developer", "tools": functions}
		body["input"] = append([]object{first}, body["input"].([]object)...)
	}
	delete(body, "tools")
	if len(others) > 0 {
		body["tools"] = others
	}
}

func isWebSearch(tool tool) bool {
	return strings.HasPrefix(tool.Type, "web_search")
}

// convertTools leaves out deferred tools. convertMessages adds those where the
// conversation loads them, which keeps everything before that point cached.
func convertTools(tools []tool) []object {
	converted := []object{}
	for _, tool := range tools {
		if tool.DeferLoading {
			continue
		}
		if isWebSearch(tool) {
			search := object{"type": "web_search"}
			if len(tool.Allowed) > 0 {
				search["filters"] = object{"allowed_domains": tool.Allowed}
			} else if len(tool.Blocked) > 0 {
				search["filters"] = object{"blocked_domains": tool.Blocked}
			}
			converted = append(converted, search)
		} else if tool.Type == "" || tool.Type == "custom" {
			converted = append(converted, object{
				"type": "function", "name": tool.Name, "description": tool.Description,
				"parameters": tool.InputSchema, "strict": false,
			})
		}
	}
	return converted
}

func convertMessages(request messagesRequest) []object {
	known := map[string]tool{}
	for _, tool := range request.Tools {
		known[tool.Name] = tool
	}
	items := []object{}
	instructions := []object{}
	add := func(role string, parts []object) {
		if len(parts) == 0 {
			return
		}
		if role == "developer" {
			instructions = append(instructions, parts[len(parts)-1])
		}
		items = append(items, object{"type": "message", "role": role, "content": parts})
	}
	load := func(names []string) {
		loaded := []tool{}
		for _, name := range names {
			if tool := known[name]; tool.DeferLoading {
				tool.DeferLoading = false
				known[name] = tool
				loaded = append(loaded, tool)
			}
		}
		if tools := convertTools(loaded); len(tools) > 0 {
			items = append(items, object{"type": "additional_tools", "role": "developer", "tools": tools})
		}
	}

	// Claude Code puts a changing billing note for Anthropic first. It would break caching here.
	if system := request.System; len(system) > 0 && strings.HasPrefix(system[0].Text, "x-anthropic-billing-header") {
		request.System = system[1:]
	}
	if system := joinText(request.System); system != "" {
		add("developer", []object{{"type": "input_text", "text": system}})
	}
	for _, message := range request.Messages {
		if message.Role == "assistant" {
			items = append(items, convertAssistant(message.Content)...)
			continue
		}
		role := message.Role
		if role == "system" {
			role = "developer"
		}
		parts := []object{}
		names := []string{}
		for _, block := range message.Content {
			switch block.Type {
			case "tool_result":
				add(role, parts)
				parts = []object{}
				items = append(items, object{
					"type": "function_call_output", "call_id": block.ToolUseID, "output": convertToolResult(block),
				})
				for _, inner := range block.Content {
					names = append(names, inner.ToolName)
				}
			case "tool_addition":
				if block.Tool == nil {
					continue
				}
				if definition := block.Tool.Definition; definition != nil {
					definition.DeferLoading = true
					known[definition.Name] = *definition
					names = append(names, definition.Name)
				}
				names = append(names, block.Tool.Name, block.Tool.ToolName)
			case "tool_removal":
			default:
				names = append(names, block.ToolName)
				if part := convertPart(block); part != nil {
					parts = append(parts, part)
				}
			}
		}
		load(names)
		add(role, parts)
	}
	markForCache(instructions)
	return items
}

// markForCache marks the first and last two instruction messages. OpenAI caches up
// to user messages and tool results by itself, but not up to the system prompt or
// the large reminders Claude Code adds later. A mark only works if the next
// request repeats it, and OpenAI allows three besides its own.
func markForCache(instructions []object) {
	for index, part := range instructions {
		if index == 0 || index >= len(instructions)-2 {
			part["prompt_cache_breakpoint"] = object{"mode": "explicit"}
		}
	}
}

func convertAssistant(content blocks) []object {
	// Newer models read text before a tool call as commentary, not as the answer.
	phase := "final_answer"
	for _, block := range content {
		if block.Type == "tool_use" {
			phase = "commentary"
		}
	}

	items := []object{}
	for _, block := range content {
		switch block.Type {
		case "text":
			if block.Text != "" {
				items = append(items, object{
					"type": "message", "role": "assistant", "phase": phase,
					"content": []object{{"type": "output_text", "text": block.Text}},
				})
			}
		case "thinking":
			if encrypted, ok := decodeReasoning(block.Signature); ok {
				items = append(items, object{"type": "reasoning", "summary": []object{}, "encrypted_content": encrypted})
			}
		case "tool_use":
			arguments := string(block.Input)
			if arguments == "" {
				arguments = "{}"
			}
			items = append(items, object{
				"type": "function_call", "call_id": block.ID, "name": block.Name, "arguments": arguments,
			})
		}
	}
	return items
}

func convertPart(block block) object {
	switch block.Type {
	case "text":
		if block.Text != "" {
			return object{"type": "input_text", "text": block.Text}
		}
	case "tool_reference":
		return object{"type": "input_text", "text": fmt.Sprintf("Tool %s is now loaded and can be called.", block.ToolName)}
	case "image":
		if block.Source != nil && (block.Source.Type == "url" || block.Source.Type == "base64") {
			return object{"type": "input_image", "image_url": sourceURL(block)}
		}
		return placeholder(block)
	case "document":
		switch {
		case block.Source == nil:
		case block.Source.Type == "text":
			return object{"type": "input_text", "text": block.Source.Data}
		case block.Source.Type == "url":
			return object{"type": "input_file", "file_url": block.Source.URL}
		case block.Source.Type == "base64":
			name := block.Title
			if name == "" {
				name = "document.pdf"
			}
			return object{"type": "input_file", "filename": name, "file_data": sourceURL(block)}
		}
		return placeholder(block)
	default:
		return placeholder(block)
	}
	return nil
}

// placeholder says something was here instead of dropping it silently.
func placeholder(block block) object {
	text := strings.TrimSpace(block.Title + "\n" + joinText(block.Content))
	if text == "" {
		text = "[" + block.Type + " content that could not be shown to this model]"
	}
	return object{"type": "input_text", "text": text}
}

func sourceURL(block block) string {
	if block.Source.Type == "url" {
		return block.Source.URL
	}
	return "data:" + block.Source.MediaType + ";base64," + block.Source.Data
}

func convertToolResult(result block) any {
	parts := []object{}
	onlyText := true
	for _, inner := range result.Content {
		if part := convertPart(inner); part != nil {
			parts = append(parts, part)
			onlyText = onlyText && part["type"] == "input_text"
		}
	}
	if result.IsError {
		parts = append([]object{{"type": "input_text", "text": "The tool call failed:"}}, parts...)
	}
	if !onlyText {
		return parts
	}
	texts := []string{}
	for _, part := range parts {
		texts = append(texts, part["text"].(string))
	}
	return strings.Join(texts, "\n")
}

func joinText(content blocks) string {
	texts := []string{}
	for _, block := range content {
		if block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}
