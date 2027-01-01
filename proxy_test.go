package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const toolTurn = `data: {"type":"response.created","response":{"id":"resp_1"}}

data: {"type":"response.output_item.added","item":{"type":"reasoning"}}

data: {"type":"response.reasoning_summary_text.delta","delta":"Thinking"}

data: {"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"SECRET"}}

data: {"type":"response.output_item.added","item":{"type":"message"}}

data: {"type":"response.output_text.delta","delta":"Hel"}

data: {"type":"response.output_text.delta","delta":"lo"}

data: {"type":"response.output_item.done","item":{"type":"message"}}

data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_1","name":"Read"}}

data: {"type":"response.function_call_arguments.delta","delta":"{\"path\":"}

data: {"type":"response.function_call_arguments.delta","delta":"\"a.txt\"}"}

data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"Read","arguments":"{\"path\":\"a.txt\"}"}}

data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":9,"input_tokens_details":{"cached_tokens":60,"cache_write_tokens":30}}}}

`

func send(t *testing.T, token, body string, upstream http.HandlerFunc) (*http.Response, string) {
	t.Helper()
	openAI := httptest.NewServer(upstream)
	defer openAI.Close()
	local := httptest.NewServer(newProxy(func() (credential, error) { return credential{bearer: "openai-key"}, nil }, "local-token", openAI.URL, "http://127.0.0.1:1", false))
	defer local.Close()
	request, _ := http.NewRequest("POST", local.URL+"/v1/messages?beta=true", strings.NewReader(body))
	request.Header.Set(tokenHeader, token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response, string(data)
}

func convert(t *testing.T, body string) string {
	t.Helper()
	var request messagesRequest
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(convertRequest(request, "session"))
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func expect(t *testing.T, text string, wanted ...string) {
	t.Helper()
	for _, want := range wanted {
		if !strings.Contains(text, want) {
			t.Errorf("missing %s\nin %s", want, text)
		}
	}
}

func TestWholeMessage(t *testing.T) {
	response, body := send(t, "local-token", `{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`,
		func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer openai-key" {
				t.Error("OpenAI did not get the OpenAI key")
			}
			io.WriteString(w, toolTurn)
		})
	if response.StatusCode != 200 {
		t.Fatal(response.Status, body)
	}
	expect(t, body, `"stop_reason":"tool_use"`, `"text":"Hello"`, `"thinking":"Thinking"`, `"input":{"path":"a.txt"}`, `"id":"call_1"`,
		`"input_tokens":10`, `"cache_read_input_tokens":60`, `"cache_creation_input_tokens":30`, encodeReasoning("SECRET"))
}

func TestStreamKeepsBlocksInOrder(t *testing.T) {
	_, body := send(t, "local-token", `{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, toolTurn) })
	events := []string{}
	for _, line := range strings.Split(body, "\n") {
		if name, ok := strings.CutPrefix(line, "event: "); ok && !strings.HasSuffix(name, "_delta") {
			events = append(events, name)
		}
	}
	block := []string{"content_block_start", "content_block_stop"}
	want := slices.Concat([]string{"message_start"}, block, block, block, []string{"message_stop"})
	if !slices.Equal(events, want) {
		t.Errorf("got %v", events)
	}
	expect(t, body, `"index":2`)
}

func TestWrongTokenNeverReachesOpenAI(t *testing.T) {
	response, _ := send(t, "guess", `{}`, func(http.ResponseWriter, *http.Request) { t.Error("request was forwarded") })
	if response.StatusCode != 401 {
		t.Error(response.Status)
	}
}

func TestErrors(t *testing.T) {
	message := `{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	response, body := send(t, "local-token", message, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"too big"}}`)
	})
	expect(t, body, "prompt is too long")
	if response.StatusCode != 400 {
		t.Error(response.Status)
	}

	response, _ = send(t, "local-token", message, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"code":"insufficient_quota","message":"no credit"}}`)
	})
	if response.Header.Get("X-Should-Retry") != "false" || response.StatusCode != 402 {
		t.Error("an empty balance should not be retried or look like a slowdown")
	}

	_, body = send(t, "local-token", message, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp_1"}}`+"\n\n")
	})
	expect(t, body, "event: error", "ended early")
}

func TestConversation(t *testing.T) {
	body := convert(t, `{"model":"gpt","max_tokens":1,"system":[{"type":"text","text":"Rules"}],"messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"x","signature":"`+encodeReasoning("SECRET")+`"},
			{"type":"thinking","thinking":"x","signature":"from-claude"},
			{"type":"text","text":"Reading"},
			{"type":"tool_use","id":"call_1","name":"Read","input":{"path":"a"}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"call_1","is_error":true,"content":"gone"},
			{"type":"text","text":"try again"}]},
		{"role":"system","content":"Reminder"},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_2","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}]}`)
	expect(t, body, `{"content":[{"prompt_cache_breakpoint":{"mode":"explicit"},"text":"Rules","type":"input_text"}],"role":"developer"`, `"encrypted_content":"SECRET"`, `"arguments":"{\"path\":\"a\"}"`, `"phase":"commentary"`,
		`"output":"The tool call failed:\ngone"`, `"role":"developer"`, `"image_url":"data:image/png;base64,AAAA"`,
		`"max_output_tokens":16`, `"store":false`, `"prompt_cache_key":"session"`)
	if strings.Count(body, `"type":"reasoning"`) != 1 {
		t.Error("only OpenAI reasoning should be replayed")
	}
}

func TestToolsLoadedMidChatKeepTheCachedStart(t *testing.T) {
	tools := `"tools":[{"name":"Now","input_schema":{}},{"name":"Later","input_schema":{},"defer_loading":true},{"name":"web_search","type":"web_search_20250305","allowed_domains":["go.dev"]}]`
	before := convert(t, `{"model":"gpt",`+tools+`,"tool_choice":{"type":"tool","name":"web_search"},"messages":[]}`)
	expect(t, before, `"name":"Now"`, `"tool_choice":{"type":"web_search"}`, `"filters":{"allowed_domains":["go.dev"]}`)
	if strings.Contains(before, `"Later"`) {
		t.Error("deferred tool was sent before it was loaded")
	}
	after := convert(t, `{"model":"gpt",`+tools+`,"messages":[
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"tool_reference","tool_name":"Later"}]}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"d","content":[{"type":"tool_reference","tool_name":"Later"}]}]},
		{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Inline","input_schema":{}}}}]}]}`)
	expect(t, after, `"name":"Inline"`)
	if strings.Count(after, `"name":"Later"`) != 1 {
		t.Error("a loaded tool should be added exactly once")
	}
	toolsOf := func(body string) string { return body[strings.LastIndex(body, `"tools":`):] }
	if toolsOf(before) != toolsOf(after) {
		t.Error("loading a tool changed the top tool list, which throws away the cache")
	}
}

func TestClaudeKeepsItsLoginButNoOtherGateway(t *testing.T) {
	env := strings.Join(claudeEnv([]string{
		"PATH=/bin", "ANTHROPIC_BASE_URL=https://old", "ANTHROPIC_AUTH_TOKEN=old-gateway", "CLAUDE_CODE_USE_BEDROCK=1",
		"CLAUDE_CODE_OAUTH_TOKEN=mine", "ANTHROPIC_CUSTOM_HEADERS=X-Team: a",
	}, "http://127.0.0.1:1", "token"), "\n")
	expect(t, env, "PATH=/bin", "ANTHROPIC_BASE_URL=http://127.0.0.1:1", "CLAUDE_CODE_OAUTH_TOKEN=mine",
		"ANTHROPIC_CUSTOM_HEADERS=X-Team: a\n"+tokenHeader+": token")
	for _, gone := range []string{"https://old", "old-gateway", "BEDROCK", "ANTHROPIC_AUTH_TOKEN"} {
		if strings.Contains(env, gone) {
			t.Errorf("%s was passed on", gone)
		}
	}
}

func TestFirstAndLatestInstructionsStayCached(t *testing.T) {
	reminder := `{"role":"system","content":"x"}`
	body := convert(t, `{"model":"gpt","messages":[`+strings.Repeat(reminder+",", 4)+reminder+`]}`)
	marks := []bool{}
	for _, item := range strings.SplitAfter(body, `"role":"developer"`)[:5] {
		marks = append(marks, strings.Contains(item, "prompt_cache_breakpoint"))
	}
	if !slices.Equal(marks, []bool{true, false, false, true, true}) {
		t.Error(marks)
	}
}

func stream(events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp_1"}}`+"\n\n")
		for _, event := range events {
			io.WriteString(w, "data: "+event+"\n\n")
		}
	}
}

const completed = `{"type":"response.completed","response":{}}`

func TestInterleavedToolCallsStaySeparate(t *testing.T) {
	_, body := send(t, "local-token", `{"model":"gpt","messages":[]}`, stream(
		`{"type":"response.function_call_arguments.delta","delta":"{\"a\""}`,
		`{"type":"response.function_call_arguments.delta","delta":"{\"b\""}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"1","name":"A","arguments":"{\"a\":1}"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"2","name":"B"}}`, completed))
	expect(t, body, `"input":{"a":1},"name":"A"`, `"input":{},"name":"B"`)
}

func TestStopSequenceCutsTheAnswer(t *testing.T) {
	_, body := send(t, "local-token", `{"model":"gpt","stop_sequences":["</block>"],"messages":[]}`,
		stream(`{"type":"response.output_text.delta","delta":"<block>no</block> extra"}`, completed))
	expect(t, body, `"stop_reason":"stop_sequence"`, `"stop_sequence":"\u003c/block\u003e"`, `"text":"\u003cblock\u003eno"`)
}

func TestWebSearchReturnsLinks(t *testing.T) {
	_, body := send(t, "local-token", `{"model":"gpt","messages":[]}`, stream(
		`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_1","action":{"type":"search","query":"go","sources":[{"url":"https://go.dev"}]}}}`, completed))
	expect(t, body, `"type":"server_tool_use"`, `"input":{"query":"go"}`, `"tool_use_id":"ws_1"`, `"url":"https://go.dev"`)
}

func TestHangsEndWithAnError(t *testing.T) {
	endless := slices.Repeat([]string{`{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"x"}}`}, maxReasoningItems+1)
	_, body := send(t, "local-token", `{"model":"gpt","stream":true,"messages":[]}`, stream(endless...))
	expect(t, body, "event: error", "without ever answering")

	idleLimit = 50 * time.Millisecond
	defer func() { idleLimit = 5 * time.Minute }()
	_, body = send(t, "local-token", `{"model":"gpt","stream":true,"messages":[]}`, func(w http.ResponseWriter, r *http.Request) {
		stream()(w, r)
		http.NewResponseController(w).Flush()
		time.Sleep(300 * time.Millisecond)
	})
	expect(t, body, "event: error", "went silent")
}

func TestBadKeyFailsAtOnce(t *testing.T) {
	response, body := send(t, "local-token", `{"model":"gpt","messages":[]}`, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"bad key"}}`)
	})
	expect(t, body, "bad key")
	if response.Header.Get("X-Should-Retry") != "false" {
		t.Error("a bad key should not be retried")
	}
}

func TestPartialConversationIsRefused(t *testing.T) {
	response, body := send(t, "local-token", `{"model":"gpt","thread":{"type":"continue"},"messages":[]}`,
		func(http.ResponseWriter, *http.Request) { t.Error("partial conversation was forwarded") })
	expect(t, body, "capability_rejected: beta_header:message-threads-2026-08-12")
	if response.StatusCode != 400 {
		t.Error(response.Status)
	}
}

func TestUnknownContentIsNotDropped(t *testing.T) {
	body := convert(t, `{"model":"gpt","messages":[{"role":"user","content":[
		{"type":"search_result","source":"https://x","title":"Title","content":[{"type":"text","text":"Found"}]},{"type":"mystery"}]}]}`)
	expect(t, body, `Title\nFound`, "[mystery content that could not be shown to this model]")
}
