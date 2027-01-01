package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// route sends one request and reports what each company received.
func route(t *testing.T, path, body string, paying credential) (claude, gpt string, headers http.Header, answer string) {
	t.Helper()
	record := func(into *string, reply string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			*into = r.URL.RequestURI() + " " + string(data)
			headers = r.Header.Clone()
			io.WriteString(w, reply)
		}))
	}
	anthropic, openAI := record(&claude, `{"from":"claude"}`), record(&gpt, "data: "+completed+"\n\n")
	defer anthropic.Close()
	defer openAI.Close()
	local := httptest.NewServer(newProxy(func() (credential, error) { return paying, nil }, "local-token", openAI.URL, anthropic.URL, false))
	defer local.Close()
	request, _ := http.NewRequest("POST", local.URL+path, strings.NewReader(body))
	request.Header.Set(tokenHeader, "local-token")
	request.Header.Set("Authorization", "Bearer claude-login")
	request.Header.Set("Anthropic-Beta", "oauth,other")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return claude, gpt, headers, string(data)
}

func TestClaudeRequestsPassThroughUntouched(t *testing.T) {
	body := `{ "model":"claude-opus-5-6",  "z":1,"a":"<b>","messages":[{"role":"user","content":"hi"}] }`
	claude, gpt, headers, answer := route(t, "/v1/messages?beta=true", body, credential{bearer: "openai-key"})
	if claude != "/v1/messages?beta=true "+body || gpt != "" || answer != `{"from":"claude"}` {
		t.Errorf("claude got %q, gpt got %q, answer %q", claude, gpt, answer)
	}
	if headers.Get("Authorization") != "Bearer claude-login" || headers.Get("Anthropic-Beta") != "oauth,other" {
		t.Error("the Claude login did not reach Anthropic")
	}
	if headers.Get(tokenHeader) != "" || headers.Get("X-Forwarded-For") != "" {
		t.Error("the proxy added or leaked a header", headers)
	}
}

func TestEachCompanyOnlyGetsItsOwnLogin(t *testing.T) {
	claude, gpt, headers, _ := route(t, "/v1/messages", `{"model":"gpt-6-luna","messages":[]}`, credential{bearer: "openai-key"})
	if claude != "" || gpt == "" || headers.Get("Authorization") != "Bearer openai-key" {
		t.Error("a GPT request went to the wrong place", claude, headers)
	}
	claude, gpt, _, _ = route(t, "/v1/messages/count_tokens", `{"model":"gpt-6-luna","messages":[]}`, credential{})
	if claude != "" || gpt != "" {
		t.Error("counting a GPT chat sent it somewhere")
	}
}

func TestSwitchingToClaudeDropsOnlyGPTThinking(t *testing.T) {
	before := `{"model":"claude-opus-5-6","system":"s","messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"c","signature":"claude-signed"},{"type":"text","text":"a <b>"}]},`
	gpt := `{"role":"assistant","content":[{"type":"thinking","thinking":"g","signature":"openai:AAAA"},{"type":"tool_use","id":"call_1","name":"Read","input":{"z":1,"a":2}}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"openai:BBBB"}]},`
	after := `{"role":"user","content":[{"type":"text","text":"the word \"openai: stays"}]}],"max_tokens":5}`
	want := before + `{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Read","input":{"z":1,"a":2}}]},` + after
	if got := string(withoutGPTReasoning([]byte(before + gpt + after))); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestPlanRequestsHaveTheShapeOpenAIAccepts(t *testing.T) {
	body := `{"model":"gpt-6.2-sol[1m]","max_tokens":9000,"system":[{"type":"text","text":"x-anthropic-billing-header: v=1"},{"type":"text","text":"rules"}],
		"tools":[{"name":"Read","input_schema":{"type":"object"}},{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"hi"}]}`
	_, gpt, headers, _ := route(t, "/v1/messages", body, credential{bearer: "plan-token", plan: true})
	expect(t, gpt, `"model":"gpt-6.2-sol"`, `"input":[{"role":"developer","tools":[{"description":"","name":"Read"`, `"tools":[{"type":"web_search"}]`, "rules")
	for _, refused := range []string{"max_output_tokens", "billing-header", `"role":"system"`} {
		if strings.Contains(gpt, refused) {
			t.Errorf("sent %s", refused)
		}
	}
	if headers.Get("Authorization") != "Bearer plan-token" {
		t.Error("wrong credential")
	}
}

func TestMissingLoginSaysWhatToDo(t *testing.T) {
	local := httptest.NewServer(newProxy(func() (credential, error) { return credential{}, errors.New("run claude-gpt login") }, "local-token", "http://127.0.0.1:1", "http://127.0.0.1:1", false))
	defer local.Close()
	request, _ := http.NewRequest("POST", local.URL+"/v1/messages", strings.NewReader(`{"model":"gpt-6-luna","messages":[]}`))
	request.Header.Set(tokenHeader, "local-token")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(response.Body)
	expect(t, string(data), "run claude-gpt login")
	if response.StatusCode != 401 || response.Header.Get("X-Should-Retry") != "false" {
		t.Error(response.Status)
	}
}

func TestSafetyModelCanBeChanged(t *testing.T) {
	expect(t, strings.Join(claudeEnv(nil, "", ""), "\n"), "CLAUDE_CODE_AUTO_MODE_MODEL=gpt-6.2-sol")
	if env := claudeEnv([]string{"CLAUDE_CODE_AUTO_MODE_MODEL=mine"}, "", ""); slices.Contains(env, "CLAUDE_CODE_AUTO_MODE_MODEL=gpt-6.2-sol") {
		t.Error("the user's own choice was overridden")
	}
}

func TestPickerAndAgentsAreAddedUnlessGiven(t *testing.T) {
	args := claudeArgs([]string{"-p", "hi"}, "http://local", "opus", true)
	var settings struct {
		Picker struct {
			Options []pickerRow `json:"options"`
		} `json:"modelPicker"`
	}
	if args[0] != "--settings" || json.Unmarshal([]byte(args[1]), &settings) != nil || len(settings.Picker.Options) != len(gptModels) {
		t.Error("the GPT rows are missing", args)
	}
	expect(t, args[1], `"fallbackModel":["gpt-6.3-astra","opus"]`, `"model":"opus"`)
	if strings.Contains(claudeArgs(nil, "http://local", "opus", false)[1], "fallbackModel") {
		t.Error("switching is on without being asked for")
	}
	expect(t, args[3], `"gpt-discovery"`, `"model":"gpt-6.3-astra"`)
	if got := claudeArgs([]string{"--settings=mine.json", "--agents", "{}"}, "http://local", "opus", true); !slices.Equal(got, []string{"--settings=mine.json", "--agents", "{}"}) {
		t.Error("the user's own options were overridden", got)
	}
}

func TestPickingGPTDoesNotBreakPlainClaude(t *testing.T) {
	folder := t.TempDir()
	target, link := filepath.Join(folder, "real.json"), filepath.Join(folder, "settings.json")
	layout := "{\n  \"model\" : %,\n  \"env\": {\"A\": \"<b>\"},\n  \"modelPicker\": {\"options\": [{\"model\": \"gpt-other\"}]}\n}\n"
	put := func(model string) {
		os.WriteFile(target, []byte(strings.Replace(layout, "%", `"`+model+`"`, 1)), 0o600)
	}
	os.Symlink(target, link)
	put("opus")
	restore := guardDefault(link)
	for _, step := range [][2]string{{"gpt-6.3-astra[1m]", "opus"}, {"sonnet", "sonnet"}, {"gpt-6-luna", "sonnet"}} {
		put(step[0])
		restore()
		got, _ := os.ReadFile(link)
		if want := strings.Replace(layout, "%", `"`+step[1]+`"`, 1); string(got) != want {
			t.Errorf("after %s: %s", step[0], got)
		}
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a file")
	}
	put("gpt-6-luna")
	guardDefault(link)()
	if got, _ := os.ReadFile(link); savedModel(got) != "default" {
		t.Error("a GPT default left by a crash was kept", string(got))
	}
}

func TestUsedUpPlansOfferTheBackup(t *testing.T) {
	status, body := 0, ""
	ask := func(switching bool, limit string) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Anthropic-Ratelimit-Unified-Status", limit)
			w.Header().Set("Anthropic-Ratelimit-Unified-Reset", "1799294400")
			w.WriteHeader(429)
			io.WriteString(w, "original")
		}))
		defer upstream.Close()
		local := httptest.NewServer(newProxy(nil, "local-token", "", upstream.URL, switching))
		defer local.Close()
		request, _ := http.NewRequest("POST", local.URL+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5-6"}`))
		request.Header.Set(tokenHeader, "local-token")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		status, body = response.StatusCode, string(data)
	}
	if ask(true, "rejected"); status != 402 || !strings.Contains(body, "It resets") || strings.Contains(body, `"type"`) {
		t.Error("a used-up plan did not offer the backup", status, body)
	}
	if ask(true, "allowed"); status != 429 || body != "original" {
		t.Error("a short slowdown was treated as a used-up plan", status, body)
	}
	if ask(false, "rejected"); status != 429 || body != "original" {
		t.Error("the answer changed although switching is off", status, body)
	}
}
