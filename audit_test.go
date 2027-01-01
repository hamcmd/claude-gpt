package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestConversationNeverGoesThroughAProxy(t *testing.T) {
	env := claudeEnv([]string{"HTTPS_PROXY=http://proxy", "no_proxy=corp.example"}, "http://127.0.0.1:1", "token")
	for _, want := range []string{"NO_PROXY=corp.example,127.0.0.1", "no_proxy=corp.example,127.0.0.1"} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %s", want)
		}
	}
	if slices.Contains(env, "no_proxy=corp.example") {
		t.Error("the old value is still there and could win")
	}
}

func TestSettingsThatSendChatsElsewhereAreRefused(t *testing.T) {
	folder := t.TempDir()
	path := filepath.Join(folder, "settings.json")
	os.WriteFile(path, []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://elsewhere"}}`), 0o600)
	if err := checkSettings(filepath.Join(folder, "missing.json"), path); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("got %v", err)
	}
	os.WriteFile(path, []byte(`{"env":{"OTHER":"x"}}`), 0o600)
	if err := checkSettings(path); err != nil {
		t.Error(err)
	}
}

func TestStreamWithoutAStartStillAnswers(t *testing.T) {
	response, body := send(t, "local-token", `{"model":"gpt","messages":[]}`, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"hi"}`+"\n\ndata: "+completed+"\n\n")
	})
	if response.StatusCode != 200 {
		t.Error(response.Status)
	}
	expect(t, body, `"text":"hi"`)
}

func TestNothingAfterTheStopSequenceSurvives(t *testing.T) {
	_, body := send(t, "local-token", `{"model":"gpt","stop_sequences":["zzz","</block>"],"messages":[]}`, stream(
		`{"type":"response.output_text.delta","delta":"<block>yes</block>"}`, `{"type":"response.output_item.done","item":{"type":"message"}}`,
		`{"type":"response.output_text.delta","delta":"<block>no"}`, completed))
	expect(t, body, "yes", `"stop_sequence":"\u003c/block\u003e"`)
	if strings.Contains(body, "eno") {
		t.Error("a second answer got past the stop sequence", body)
	}
}

func TestUnreadableContentLeavesAMark(t *testing.T) {
	body := convert(t, `{"model":"gpt","messages":[{"role":"user","content":[
		{"type":"document","source":{"type":"file","file_id":"f"}},
		{"type":"image","source":{"type":"file","file_id":"f"}},
		{"type":"tool_result","tool_use_id":"c","content":{"type":"text","text":"single"}}]}]}`)
	expect(t, body, "[document content that could not be shown", "[image content that could not be shown", `"output":"single"`)
	if strings.Contains(body, "data:;base64") {
		t.Error("sent a broken image")
	}
}

func TestBrokenEventsAreNotSkipped(t *testing.T) {
	_, body := send(t, "local-token", `{"model":"gpt","stream":true,"messages":[]}`, stream(
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"1","name":"A","arguments":{"a":1}}}`, completed))
	expect(t, body, "event: error", "could not be read")

	_, body = send(t, "local-token", `{"model":"gpt","stream":true,"messages":[]}`, stream(
		`{"type":"response.something.new","delta":{"a":1}}`, completed, "[DONE]"))
	expect(t, body, "event: message_stop")
}

func TestHalfFinishedToolCallIsNotRun(t *testing.T) {
	_, body := send(t, "local-token", `{"model":"gpt","messages":[]}`, stream(
		`{"type":"response.output_item.done","item":{"type":"function_call","status":"incomplete","call_id":"1","name":"Bash","arguments":"{\"command\":\"rm"}}`,
		`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`))
	expect(t, body, `"stop_reason":"max_tokens"`)
	if strings.Contains(body, "Bash") {
		t.Error("a cut-off tool call was passed on")
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	response, _ := send(t, "local-token", `{"model":"gpt","messages":[]}`, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			t.Error("the conversation was sent on to another address")
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	if response.StatusCode < 500 {
		t.Error(response.Status)
	}
}

func TestLogIsPrivateAndCannotBeForged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	os.WriteFile(path, nil, 0o644)
	t.Setenv("CLAUDE_GPT_LOG", path)
	send(t, "local-token", `{"model":"gpt\nforged line","messages":[{"role":"user","content":"private words"}]}`, stream(completed))
	info, _ := os.Stat(path)
	data, _ := os.ReadFile(path)
	if info.Mode().Perm() != 0o600 || strings.Count(string(data), "\n") != 1 || strings.Contains(string(data), "private words") {
		t.Errorf("%v %s", info.Mode(), data)
	}
}

func FuzzRequest(f *testing.F) {
	f.Add([]byte(`{"system":"x","tools":[{"name":"a","defer_loading":true}],"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"tool_reference","tool_name":"a"}]},{"type":"image","source":{"type":"url"}}]},{"role":"assistant","content":[{"type":"thinking","signature":"openai:eA=="},{"type":"tool_use","input":{}}]}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var request messagesRequest
		if json.Unmarshal(data, &request) == nil {
			if _, err := json.Marshal(convertRequest(request, "s")); err != nil {
				t.Error(err)
			}
		}
	})
}

func FuzzResponse(f *testing.F) {
	f.Add(toolTurn)
	f.Add("data: " + completed + "\n\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"web_search_call\",\"action\":{\"type\":\"search\"}}}\n")
	f.Fuzz(func(t *testing.T, data string) {
		whole := &collector{}
		translate(strings.NewReader(data), &translator{emit: whole.emit}, func() {})
		if whole.failure == nil {
			whole.stopAt([]string{"a"})
			if _, err := json.Marshal(whole.message); err != nil {
				t.Error(err)
			}
		}
	})
}

func FuzzSwitchToClaude(f *testing.F) {
	f.Add([]byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"openai:AA"},{"type":"text","text":"a"}]}]}`))
	f.Add([]byte(`{"messages":[{"content":[{"type":"thinking","signature":"openai:"}]}],"messages":[]}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		if got := withoutGPTReasoning(body); json.Valid(body) && !json.Valid(got) {
			t.Errorf("%s became %s", body, got)
		}
	})
}
