package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestChatsReopenOnClaude(t *testing.T) {
	const session = "7a137d9f-7b33-4f66-af62-98ec8303f0a7"
	const gpt = `{"type":"assistant","message":{"model":"gpt-6-luna","content":[{"type":"tool_use","input":{"model":"gpt-6-luna","text":"<b>"}}]},"requestedModel":"gpt-6-luna"}`
	const sonnet = `{"type":"assistant","message":{"model":"claude-sonnet-5-6","content":[]}}`
	const notice = `{"type":"assistant","message":{"model":"<synthetic>","content":[]}}`
	const typed = `{"type":"user","message":{"content":"say \"assistant\" and \"model\":\"gpt-6-luna\""}}`
	renamed := func(model string) string { return strings.Replace(gpt, "gpt-6-luna", model, 1) }
	for name, test := range map[string]struct{ before, after []string }{
		"only gpt":         {[]string{typed, gpt, gpt, typed}, []string{typed, gpt, renamed(reopenModel), typed}},
		"claude before":    {[]string{sonnet, typed, gpt}, []string{sonnet, typed, renamed("claude-sonnet-5-6")}},
		"ends on claude":   {[]string{gpt, sonnet, typed}, []string{gpt, sonnet, typed}},
		"ends on a notice": {[]string{gpt, notice}, []string{renamed(reopenModel), notice}},
		"half a line":      {[]string{gpt, `{"type":"assistant","mess`}, []string{renamed(reopenModel), `{"type":"assistant","mess`}},
		"no answer":        {[]string{typed}, []string{typed}},
		"empty":            {nil, nil},
	} {
		for _, ending := range []string{"", "\n"} {
			projects := t.TempDir()
			path := filepath.Join(projects, "one", session+".jsonl")
			os.Mkdir(filepath.Dir(path), 0o700)
			os.WriteFile(path, []byte(strings.Join(test.before, "\n")+ending), 0o600)
			old := time.Now().Add(-time.Hour).Truncate(time.Second)
			os.Chtimes(path, old, old)
			reopenOnClaude(projects, []string{session, "../../" + session, "*"})
			data, _ := os.ReadFile(path)
			if want := strings.Join(test.after, "\n") + ending; string(data) != want {
				t.Errorf("%s: got %s", name, data)
			}
			info, _ := os.Stat(path)
			files, _ := os.ReadDir(filepath.Dir(path))
			if info.Mode().Perm() != 0o600 || !info.ModTime().Equal(old) || len(files) != 1 {
				t.Errorf("%s: left %v %v %d files", name, info.Mode(), info.ModTime(), len(files))
			}
		}
	}
}
