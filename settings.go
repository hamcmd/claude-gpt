package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

func settingsFiles(home string) []string {
	config := cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude"))
	return []string{
		filepath.Join(config, "settings.json"),
		filepath.Join(".claude", "settings.json"),
		filepath.Join(".claude", "settings.local.json"),
	}
}

// checkSettings refuses settings that beat ours and would send the chat elsewhere.
func checkSettings(paths ...string) error {
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var settings struct {
			Env map[string]any `json:"env"`
		}
		if json.Unmarshal(data, &settings) == nil && settings.Env["ANTHROPIC_BASE_URL"] != nil {
			return fmt.Errorf("%s sets ANTHROPIC_BASE_URL, which would send this chat somewhere else. Remove it first", path)
		}
	}
	return nil
}

func savedModel(data []byte) string {
	var settings struct {
		Model string `json:"model"`
	}
	json.Unmarshal(data, &settings)
	return settings.Model
}

// guardDefault undoes what /model does on Enter: it saves the pick as the default for
// plain claude too, which cannot run GPT. The open session keeps its model.
func guardDefault(path string) (restore func()) {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	data, _ := os.ReadFile(path)
	usual := savedModel(data)
	if usual == "" || isGPT(usual) {
		usual = "default"
	}
	return func() {
		data, err := os.ReadFile(path)
		picked := savedModel(data)
		if err != nil {
			return
		}
		if !isGPT(picked) {
			usual = cmp.Or(picked, "default")
			return
		}
		saved := regexp.MustCompile(`("model"\s*:\s*)"` + regexp.QuoteMeta(picked) + `"`)
		info, err := os.Stat(path)
		if err != nil || len(saved.FindAllIndex(data, 2)) != 1 {
			return
		}
		quoted, _ := json.Marshal(usual)
		fixed := saved.ReplaceAllFunc(data, func(match []byte) []byte {
			return append(saved.FindSubmatch(match)[1], quoted...)
		})
		temporary := fmt.Sprintf("%s.claude-gpt.%d", path, os.Getpid())
		if os.WriteFile(temporary, fixed, info.Mode().Perm()) != nil || os.Rename(temporary, path) != nil {
			os.Remove(temporary)
		}
	}
}

func repeat(every time.Duration, action func()) {
	for range time.Tick(every) {
		action()
	}
}
