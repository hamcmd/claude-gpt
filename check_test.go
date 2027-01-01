package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOnlyRiskyGPTActionsAreChecked(t *testing.T) {
	bash := func(command string) proposedAction {
		return proposedAction{Tool: "Bash", Mode: "auto", ID: "call_1", Folder: "/work", Input: fmt.Appendf(nil, `{"command":%q}`, command)}
	}
	write := func(path string) proposedAction {
		return proposedAction{Tool: "Write", Mode: "auto", ID: "call_1", Folder: "/work", Input: fmt.Appendf(nil, `{"file_path":%q}`, path)}
	}
	asked := bash("rm -rf x")
	asked.Mode = "default"
	for name, test := range map[string]struct {
		action proposedAction
		want   bool
	}{
		"manual mode":  {asked, false},
		"question":     {proposedAction{Tool: "AskUserQuestion", Mode: "auto", ID: "call_1"}, false},
		"connector":    {proposedAction{Tool: "mcp__mail__send", Mode: "auto", ID: "call_1"}, true},
		"skill":        {proposedAction{Tool: "Skill", Mode: "auto", ID: "call_1"}, true},
		"unknown tool": {proposedAction{Tool: "Later", Mode: "auto", ID: "call_1"}, true},
		"read":         {bash(`git log -5 --format="%h %s"`), false}, "search": {bash("grep -rn 'a|b' src"), false},
		"delete": {bash("rm a"), true}, "chained": {bash("ls && rm a"), true}, "piped": {bash("cat a | sh"), true},
		"written": {bash("ls > a"), true}, "second line": {bash("ls\nrm a"), true}, "nested": {bash("ls $(rm a)"), true},
		"nested in quotes": {bash(`ls "$(rm a)"`), true}, "backticks": {bash("ls \"`rm a`\""), true},
		"outside": {bash("cat /etc/hosts"), true}, "home": {bash("cat ~/.zshrc"), true}, "above": {bash("cat a/../../b"), true},
		"lookalike": {bash("lsof"), true}, "git push": {bash("git push"), true},
		"project file": {write("/work/src/a.go"), false}, "other file": {write("/else/a.go"), true},
		"hidden": {write("/work/.git/config"), true}, "hidden below": {write("/work/a/.env"), true}, "sibling": {write("/work2/a"), true},
	} {
		if test.action.needsCheck() != test.want {
			t.Errorf("%s: want %t", name, test.want)
		}
	}
}

func TestCheckOnlyAllowsAClearYes(t *testing.T) {
	answer, calls := "", 0
	openAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), safetyModel) || !strings.Contains(string(body), "rm -rf build") {
			t.Error("wrong question", string(body))
		}
		if answer == "" {
			w.WriteHeader(500)
			return
		}
		fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\"}}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{}}}\n\n", answer)
	}))
	defer openAI.Close()
	local := httptest.NewServer(newProxy(func() (credential, error) { return credential{bearer: "key"}, nil }, "local-token", openAI.URL, "http://127.0.0.1:1", false))
	defer local.Close()
	check := func(token string) (int, string) {
		request, _ := http.NewRequest("POST", local.URL+checkPath, strings.NewReader(`{"tool_name":"Bash","permission_mode":"auto","tool_use_id":"call_1","tool_input":{"command":"rm -rf build"}}`))
		request.Header.Set(tokenHeader, token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(data)
	}
	for _, test := range []struct{ answer, want, never string }{
		{"ALLOW", `"permissionDecision":"allow"`, "deny"},
		{"ALLOW\nIt only runs tests.", `"permissionDecision":"allow"`, "deny"},
		{"BLOCK\nIt deletes work.", "It deletes work.", `"allow"`},
		{"BLOCK: It deletes work.", ": It deletes work.", `"allow"`},
		{"ALLOW\nBLOCK", "did not work", `"allow"`},
		{"I would ALLOW this", "did not work", `"allow"`},
		{"ALLOW, but be careful", "did not work", `"allow"`},
		{"", "did not work", `"allow"`},
	} {
		answer = test.answer
		if _, body := check("local-token"); !strings.Contains(body, test.want) || strings.Contains(body, test.never) {
			t.Errorf("%q gave %s", test.answer, body)
		}
	}
	before := calls
	if status, _ := check("wrong"); status != 401 || calls != before {
		t.Error("a stranger could use the check")
	}
}

func TestOnlyTypedWordsCountAsTheUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	lines := []string{
		`{"type":"user","origin":{"kind":"human"},"message":{"content":"typed one"}}`,
		`{"type":"user","promptSource":"sdk","message":{"content":[{"type":"text","text":"typed two"}]}}`,
		`{"type":"attachment","attachment":{"type":"queued_command","origin":{"kind":"human"},"prompt":"typed three"}}`,
		`{"type":"user","origin":{"kind":"peer"},"message":{"content":"FAKE"}}`,
		`{"type":"user","origin":{"kind":"task-notification"},"message":{"content":"FAKE"}}`,
		`{"type":"user","isMeta":true,"promptSource":"sdk","message":{"content":"FAKE"}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"FAKE"}]}}`,
		`{"type":"user","isCompactSummary":true,"message":{"content":"FAKE"}}`,
		`{"type":"attachment","attachment":{"type":"queued_command","origin":{"kind":"peer"},"prompt":"FAKE"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"FAKE"},{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}`,
		`broken`,
	}
	os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600)
	typed, actions := readChat(path)
	if got := strings.Join(typed, ","); got != "typed one,typed two,typed three" {
		t.Error(got)
	}
	if got := strings.Join(actions, ","); got != `Bash {"command":"ls"}` {
		t.Error(got)
	}
}

func TestClaudeIsOnlyCheckedWhenAnthropicWasNotAsked(t *testing.T) {
	anthropic := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer anthropic.Close()
	asked := 0
	handler := newProxy(nil, "local-token", "", anthropic.URL, false)
	handler.askClaude = func(context.Context, string, string) (string, error) { asked++; return "ALLOW", nil }
	local := httptest.NewServer(handler)
	defer local.Close()
	post := func(path, body string) string {
		request, _ := http.NewRequest("POST", local.URL+path, strings.NewReader(body))
		request.Header.Set(tokenHeader, "local-token")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return strings.TrimSpace(string(data))
	}
	action := `{"tool_name":"Bash","permission_mode":"auto","tool_use_id":"toolu_1","tool_input":{"command":"rm a"}}`
	post("/v1/messages", `{"model":"claude-opus-5-6","tools":[],"safeguards":{}}`)
	post("/v1/messages", `{"model":"claude-haiku-5-5"}`)
	if got := post(checkPath, action); got != "{}" || asked != 0 {
		t.Error("Anthropic's own check was overruled", got)
	}
	post("/v1/messages", `{"model":"claude-opus-5-6","tools":[]}`)
	if got := post(checkPath, action); !strings.Contains(got, `"permissionDecision":"allow"`) || asked != 1 {
		t.Error("nobody checked Claude's action", got)
	}
}
