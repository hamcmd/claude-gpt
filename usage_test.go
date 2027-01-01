package main

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPickerShowsTheNewestOfEachFamily(t *testing.T) {
	ids := []string{
		"gpt-6.9-astra", "gpt-6.10-astra", "gpt-6.10-astra-healthcare", "gpt-5.6-terra", "gpt-6-luna", "gpt-7-nova", "gpt-6.2-sol",
		"gpt-5.3-codex", "gpt-live-1", "gpt-image-2", "o9-sol", `gpt-6-x"y`, "gpt-99999999999999999999-sol",
	}
	got := []string{}
	for _, row := range pickerRows(ids) {
		got = append(got, row.ID+"="+row.Label)
	}
	want := "gpt-6.10-astra=GPT-6.10 Astra, gpt-6.10-astra[1m]=GPT-6.10 Astra 1M, gpt-6.2-sol=GPT-6.2 Sol, gpt-6-luna=GPT-6 Luna, gpt-7-nova=GPT-7 Nova"
	if strings.Join(got, ", ") != want {
		t.Error(got)
	}
}

func TestModelListIsReadForTheNextStart(t *testing.T) {
	builtIn := gptModels
	defer func() { gptModels = builtIn }()
	reply := `{"data":[{"id":"gpt-7-astra"},{"id":"gpt-6.2-sol"},{"id":"gpt-audio"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, reply) }))
	defer server.Close()
	account := &account{folder: t.TempDir(), openAI: server.URL}

	if err := account.refreshModels(credential{}); err != nil {
		t.Fatal(err)
	}
	account.useSavedModels()
	if gptModels[0].ID != "gpt-7-astra" || gptFamily("sol").ID != "gpt-6.2-sol" || gptFamily("luna").ID != "gpt-7-astra" {
		t.Error(gptModels)
	}
	for _, reply = range []string{`{"data":[]}`, `{"error":{"message":"no"}}`, `<html>`} {
		if account.refreshModels(credential{}) == nil {
			t.Error("accepted", reply)
		}
	}
	reply = `{"models":[{"slug":"gpt-6.3-astra","visibility":"hide"},{"slug":"gpt-6.2-sol","visibility":"list"}]}`
	account.refreshModels(credential{plan: true})
	account.useSavedModels()
	if gptModels[0].ID != "gpt-7-astra" {
		t.Error("the plan's list replaced the key's", gptModels)
	}
	account.write("billing", []byte("plan\n"))
	account.useSavedModels()
	if gptModels[0].ID != "gpt-6.2-sol" {
		t.Error("the plan shows a model it does not offer", gptModels)
	}
}

func TestCostFollowsThePriceList(t *testing.T) {
	for name, test := range map[string]struct {
		entry usageEntry
		want  float64
	}{
		"plain":   {usageEntry{Model: "gpt-6.3-astra", Input: 200_000, Cached: 100_000, Written: 50_000, Output: 10_000}, 0.4 + 0.04 + 0.5 + 0.4},
		"fast":    {usageEntry{Model: "gpt-6.2-sol", Input: 100_000, Output: 10_000, Fast: true}, 0.4 + 0.2},
		"long":    {usageEntry{Model: "gpt-6.2-sol", Input: 300_000, Output: 10_000}, 1.2 + 0.15},
		"strange": {usageEntry{Model: "gpt-6.2-sol", Input: 10, Cached: 1_000_000}, 0.1},
	} {
		if got, known := test.entry.cost(); !known || math.Abs(got-test.want) > 1e-9 {
			t.Error(name, got, known)
		}
	}
	if _, known := (usageEntry{Model: "gpt-9-nova"}).cost(); known {
		t.Error("made up a price")
	}
}

func TestUsageIsCountedByDayAndKeptPrivate(t *testing.T) {
	account := &account{folder: t.TempDir()}
	now := time.Now()
	account.record(usageEntry{Model: "gpt-6.2-sol", Input: 1_000_000, Output: 1000})
	account.record(usageEntry{Model: "gpt-6.2-sol", Input: 100_000, Output: 1000, Plan: true, Fast: true})
	today := filepath.Join(account.usageFolder(), now.Format(dayFormat)+".jsonl")
	if info, err := os.Stat(today); err != nil || info.Mode().Perm() != 0o600 {
		t.Error("usage is not private", err)
	}
	day := func(ago int) string {
		return filepath.Join(account.usageFolder(), now.AddDate(0, 0, -ago).Format(dayFormat)+".jsonl")
	}
	os.WriteFile(day(6), []byte(`{"model":"gpt-9-nova","input":5,"output":1}`+"\nhalf a li"), 0o600)
	os.WriteFile(day(29), []byte(`{"model":"gpt-6-luna","input":2000,"output":1}`+"\n"), 0o600)
	os.WriteFile(day(30), []byte(`{"model":"gpt-6-luna","input":7777777,"output":1}`+"\n"), 0o600)

	output := &strings.Builder{}
	account.showUsage(output, now)
	_, rest, _ := strings.Cut(output.String(), "Today")
	first, rest, _ := strings.Cut(rest, "Last 7 days")
	week, month, _ := strings.Cut(rest, "Last 30 days")
	expect(t, first, "gpt-6.2-sol ", "$4.01", "gpt-6.2-sol fast (plan)", "in plan", "1.0M")
	expect(t, week, "gpt-9-nova", "no price")
	expect(t, month, "gpt-6-luna", "2.0k")
	if strings.Contains(first, "nova") || strings.Contains(week, "luna") || strings.Contains(month, "7.8M") {
		t.Error(output)
	}
	if _, err := os.Stat(day(30)); err == nil {
		t.Error("old usage was kept")
	}
}

func TestFastModeIsAskedForAndGivenUpWhenRefused(t *testing.T) {
	for name, test := range map[string]struct {
		plan    bool
		fast    bool
		refusal string
		tiers   []string
		answer  string
	}{
		"off":               {false, false, "", []string{"default"}, "msg"},
		"off on a plan":     {true, false, "", []string{""}, "msg"},
		"on":                {false, true, "", []string{"fast"}, "msg"},
		"refused":           {false, true, `{"error":{"message":"bad service_tier"}}`, []string{"fast", "default"}, "msg"},
		"refused on a plan": {true, true, `{"error":{"code":"subscription_sharing_unsupported_capability"}}`, []string{"fast", ""}, "msg"},
		"other bad answer":  {false, true, `{"error":{"message":"bad tool"}}`, []string{"fast"}, "bad tool"},
	} {
		tiers := []string{}
		openAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tier string `json:"service_tier"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			tiers = append(tiers, body.Tier)
			if body.Tier == "fast" && test.refusal != "" {
				w.WriteHeader(400)
				io.WriteString(w, test.refusal)
				return
			}
			io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_1","service_tier":"`+body.Tier+`","usage":{"input_tokens":5}}}`+"\n\n")
		}))
		handler := newProxy(func() (credential, error) { return credential{bearer: "key", plan: test.plan, fast: test.fast}, nil }, "token", openAI.URL, "http://127.0.0.1:1", false)
		recorded := []usageEntry{}
		handler.record = func(entry usageEntry) { recorded = append(recorded, entry) }
		request := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"gpt-6.3-astra[1m]","messages":[]}`))
		request.Header.Set(tokenHeader, "token")
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, request)
		openAI.Close()
		expect(t, answer.Body.String(), test.answer)
		if strings.Join(tiers, ",") != strings.Join(test.tiers, ",") {
			t.Error(name, tiers)
		}
		wasFast := test.fast && test.refusal == ""
		if test.answer == "msg" && (len(recorded) != 1 || recorded[0].Fast != wasFast || recorded[0].Model != "gpt-6.3-astra") {
			t.Error(name, recorded)
		}
	}
}

func TestWithoutAClaudeLoginNothingGoesToAnthropic(t *testing.T) {
	anthropic := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("Anthropic was called") }))
	defer anthropic.Close()
	handler := newProxy(nil, "token", "", anthropic.URL, false)
	handler.signedOut = true
	for path, body := range map[string]string{"/v1/messages": `{"model":"claude-opus-5-6"}`, "/v1/models": ""} {
		request := httptest.NewRequest("POST", path, strings.NewReader(body))
		request.Header.Set(tokenHeader, "token")
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, request)
		if answer.Code != 401 || answer.Header().Get("X-Should-Retry") != "false" {
			t.Error(path, answer.Code)
		}
		expect(t, answer.Body.String(), "claude auth login")
	}

	env := strings.Join(gptOnlyEnv(), "\n")
	expect(t, env, "ANTHROPIC_DEFAULT_HAIKU_MODEL=gpt-6-luna", "ANTHROPIC_DEFAULT_SONNET_MODEL=gpt-6.2-sol", "ANTHROPIC_DEFAULT_OPUS_MODEL_NAME=GPT-6.3 Astra")

	folder := t.TempDir()
	for name, test := range map[string]struct {
		script string
		want   bool
	}{
		"out":     {`echo '{"loggedIn": false}'; exit 1`, true},
		"in":      {`echo '{"loggedIn": true}'`, false},
		"unclear": {`echo 'unknown command'; exit 1`, false},
	} {
		path := filepath.Join(folder, name)
		os.WriteFile(path, []byte("#!/bin/sh\n"+test.script+"\n"), 0o700)
		if got := claudeSignedOut(path); got != test.want {
			t.Error(name, got)
		}
	}
}
