package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
)

type openAIError struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

type openAIUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	Details      struct {
		Cached     int `json:"cached_tokens"`
		CacheWrite int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
}

type openAIEvent struct {
	Type    string `json:"type"`
	Delta   string `json:"delta"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Item    struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Status    string `json:"status"`
		Encrypted string `json:"encrypted_content"`
		Action    struct {
			Type    string `json:"type"`
			Query   string `json:"query"`
			Sources []struct {
				URL string `json:"url"`
			} `json:"sources"`
		} `json:"action"`
	} `json:"item"`
	Response struct {
		ID         string       `json:"id"`
		Error      *openAIError `json:"error"`
		Usage      openAIUsage  `json:"usage"`
		Tier       string       `json:"service_tier"`
		Incomplete *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
}

const (
	maxSearchLinks = 20
	// A healthy response has under twenty reasoning items. OpenAI sometimes sends
	// thousands and never answers, which would hang the session.
	maxReasoningItems = 200
)

// translator turns OpenAI stream events into Anthropic ones. Anthropic blocks must
// not overlap but OpenAI items can, so tool calls are sent whole once finished.
type translator struct {
	model    string
	emit     func(event string, data object)
	index    int
	open     string
	started  bool
	usedTool bool
	thoughts int
	done     bool
	usage    openAIUsage
	fast     bool
}

func (t *translator) start(kind string, content object) {
	t.stop()
	t.open = kind
	t.emit("content_block_start", object{"type": "content_block_start", "index": t.index, "content_block": content})
}

func (t *translator) ensure(kind string, content object) {
	if t.open != kind {
		t.start(kind, content)
	}
}

func (t *translator) delta(delta object) {
	t.emit("content_block_delta", object{"type": "content_block_delta", "index": t.index, "delta": delta})
}

func (t *translator) stop() {
	if t.open != "" {
		t.emit("content_block_stop", object{"type": "content_block_stop", "index": t.index})
		t.index++
		t.open = ""
	}
}

func (t *translator) fail(failure openAIError) {
	t.done = true
	_, kind, message := describeError(0, failure)
	t.emit("error", errorBody(kind, message))
}

func (t *translator) begin(id string) {
	if !t.started {
		t.started = true
		t.emit("message_start", object{"type": "message_start", "message": object{
			"id": strings.Replace(id, "resp_", "msg_", 1), "type": "message", "role": "assistant",
			"model": t.model, "content": []object{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": object{"input_tokens": 0, "output_tokens": 0},
		}})
	}
}

func (t *translator) handle(event openAIEvent) {
	if event.Type != "error" && event.Type != "response.failed" {
		t.begin(event.Response.ID)
	}
	switch event.Type {
	case "response.reasoning_summary_text.delta":
		t.ensure("thinking", newThinking())
		t.delta(object{"type": "thinking_delta", "thinking": event.Delta})
	case "response.reasoning_summary_part.done":
		t.ensure("thinking", newThinking())
		t.delta(object{"type": "thinking_delta", "thinking": "\n\n"})
	case "response.output_text.delta", "response.refusal.delta":
		t.ensure("text", object{"type": "text", "text": ""})
		t.delta(object{"type": "text_delta", "text": event.Delta})

	case "response.output_item.done":
		t.finishItem(event)

	case "response.completed", "response.incomplete":
		t.stop()
		t.done = true
		t.usage = event.Response.Usage
		t.fast = event.Response.Tier == "fast" || event.Response.Tier == "priority"
		reason := "end_turn"
		if t.usedTool {
			reason = "tool_use"
		}
		if event.Response.Incomplete != nil {
			reason = "max_tokens"
			if event.Response.Incomplete.Reason == "content_filter" {
				reason = "refusal"
			}
		}
		t.emit("message_delta", object{
			"type": "message_delta", "delta": object{"stop_reason": reason, "stop_sequence": nil}, "usage": convertUsage(t.usage),
		})
		t.emit("message_stop", object{"type": "message_stop"})

	case "response.failed":
		failure := openAIError{Message: "OpenAI could not finish the response"}
		if event.Response.Error != nil {
			failure = *event.Response.Error
		}
		t.fail(failure)
	case "error":
		t.fail(openAIError{Code: event.Code, Message: event.Message})
	}
}

func (t *translator) finishItem(event openAIEvent) {
	item := event.Item
	switch item.Type {
	case "message":
		if t.open == "text" {
			t.stop()
		}
	case "reasoning":
		if t.thoughts++; t.thoughts > maxReasoningItems {
			t.fail(openAIError{Message: "OpenAI kept reasoning without ever answering. Try again"})
			return
		}
		if item.Encrypted != "" {
			t.ensure("thinking", newThinking())
			t.delta(object{"type": "signature_delta", "signature": encodeReasoning(item.Encrypted)})
		}
		if t.open == "thinking" {
			t.stop()
		}
	case "function_call":
		if item.Status == "incomplete" {
			return
		}
		t.usedTool = true
		t.start("tool_use", object{"type": "tool_use", "id": item.CallID, "name": item.Name, "input": object{}})
		t.delta(object{"type": "input_json_delta", "partial_json": cmp.Or(item.Arguments, "{}")})
		t.stop()
	case "web_search_call":
		if item.Action.Type != "search" {
			return
		}
		query, _ := json.Marshal(object{"query": item.Action.Query})
		t.start("server_tool_use", object{"type": "server_tool_use", "id": item.ID, "name": "web_search", "input": object{}})
		t.delta(object{"type": "input_json_delta", "partial_json": string(query)})
		links := []object{}
		for _, source := range item.Action.Sources[:min(len(item.Action.Sources), maxSearchLinks)] {
			links = append(links, object{"type": "web_search_result", "title": source.URL, "url": source.URL, "encrypted_content": "", "page_age": nil})
		}
		t.start("web_search_tool_result", object{"type": "web_search_tool_result", "tool_use_id": item.ID, "content": links})
		t.stop()
	}
}

func newThinking() object {
	return object{"type": "thinking", "thinking": "", "signature": ""}
}

// convertUsage splits the input count, because Anthropic reports cached tokens
// separately and OpenAI includes them in the total.
func convertUsage(usage openAIUsage) object {
	return object{
		"input_tokens":                max(usage.InputTokens-usage.Details.Cached-usage.Details.CacheWrite, 0),
		"cache_read_input_tokens":     usage.Details.Cached,
		"cache_creation_input_tokens": usage.Details.CacheWrite,
		"output_tokens":               usage.OutputTokens,
	}
}

func errorBody(kind, message string) object {
	return object{"type": "error", "error": object{"type": kind, "message": message}}
}

// planLimitCode means the ChatGPT plan, or the limit set for this app, is used up.
const planLimitCode = "subscription_sharing_usage_limit_exceeded"

func describeError(status int, failure openAIError) (int, string, string) {
	message := failure.Message
	if message == "" {
		message = fmt.Sprintf("OpenAI returned status %d", status)
	}
	switch {
	case failure.Code == planLimitCode:
		return 402, "billing_error", "Your ChatGPT plan usage limit is reached. " + message + " Manage usage: " + usagePage + " or run claudex use key"
	case failure.Code == "insufficient_quota":
		return 402, "billing_error", "Your OpenAI API credit or spend limit is used up. " + message
	case failure.Code == "context_length_exceeded":
		// Claude Code compacts the conversation when it sees this exact phrase.
		return 400, "invalid_request_error", "prompt is too long: " + message
	case failure.Code == "server_is_overloaded" || failure.Code == "slow_down" || status == 503:
		return 529, "overloaded_error", message
	case status == 401:
		return status, "authentication_error", message
	case status == 403:
		return status, "permission_error", message
	case status == 404:
		return status, "not_found_error", message
	case status == 429 || failure.Code == "rate_limit_exceeded":
		return status, "rate_limit_error", message
	case status >= 400 && status < 500:
		return status, "invalid_request_error", message
	}
	return status, "api_error", message
}

// collector rebuilds one complete message for callers that did not ask to stream.
type collector struct {
	message object
	content []object
	partial strings.Builder
	failure object
}

func (c *collector) emit(event string, data object) {
	switch event {
	case "message_start":
		c.message = data["message"].(object)
	case "content_block_start":
		c.content = append(c.content, data["content_block"].(object))
		c.partial.Reset()
	case "content_block_delta":
		delta, current := data["delta"].(object), c.content[len(c.content)-1]
		switch delta["type"] {
		case "text_delta":
			c.partial.WriteString(delta["text"].(string))
			current["text"] = c.partial.String()
		case "thinking_delta":
			c.partial.WriteString(delta["thinking"].(string))
			current["thinking"] = c.partial.String()
		case "signature_delta":
			current["signature"] = delta["signature"]
		case "input_json_delta":
			c.partial.WriteString(delta["partial_json"].(string))
		}
	case "content_block_stop":
		current := c.content[len(c.content)-1]
		if current["input"] == nil {
			return
		}
		if !json.Valid([]byte(c.partial.String())) {
			c.failure = errorBody("api_error", "OpenAI sent a tool call that could not be read")
			return
		}
		current["input"] = json.RawMessage(c.partial.String())
	case "message_delta":
		c.message["content"] = append([]object{}, c.content...)
		c.message["stop_reason"] = data["delta"].(object)["stop_reason"]
		c.message["usage"] = data["usage"]
	case "error":
		c.failure = data
	}
}

// stopAt applies stop sequences, which OpenAI does not support.
// ponytail: whole messages only. Claude Code uses them for short safety checks,
// which never stream. Streaming would need text held back while it might match.
func (c *collector) stopAt(sequences []string) {
	for index, block := range c.content {
		text, _ := block["text"].(string)
		cut, found := len(text), ""
		for _, sequence := range sequences {
			if at := strings.Index(text, sequence); sequence != "" && at >= 0 && at < cut {
				cut, found = at, sequence
			}
		}
		if found != "" {
			block["text"] = text[:cut]
			c.message["content"] = c.content[:index+1]
			c.message["stop_reason"], c.message["stop_sequence"] = "stop_sequence", found
			return
		}
	}
}
