package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Claude Code reopens a chat on the model that answered last, and plain claude cannot
// run GPT. So when claude-gpt closes, the last answer of each chat that used GPT gets a
// Claude model's name. Nothing else in the chat changes.

// reopenModel is used for chats Claude never answered in. Short names do not work here.
const reopenModel = "claude-opus-5-6"

var sessionID = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

func reopenOnClaude(projects string, sessions []string) {
	for _, session := range sessions {
		if !sessionID.MatchString(session) {
			continue
		}
		paths, _ := filepath.Glob(filepath.Join(projects, "*", session+".jsonl"))
		for _, path := range paths {
			if err := renameLastAnswer(path); err != nil {
				fmt.Fprintln(os.Stderr, "claude-gpt: to reopen this chat in plain claude, add --model opus:", err)
			}
		}
	}
}

func renameLastAnswer(path string) error {
	before, err := os.Stat(path)
	if err != nil {
		return err
	}
	chat, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	start, line, current, usual := lastAnswer(chat)
	if !isGPT(current) {
		return nil
	}
	renamed := bytes.Replace(line, []byte(`"model":"`+current+`"`), []byte(`"model":"`+usual+`"`), 1)
	if answeredBy(renamed) != usual {
		return fmt.Errorf("%s has an unknown format", path)
	}

	// The chat is replaced in one step, so a crash cannot leave half of it.
	temporary, err := os.CreateTemp(filepath.Dir(path), ".claude-gpt-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	for _, part := range [][]byte{chat[:start], renamed, chat[start+len(line):]} {
		if _, err := temporary.Write(part); err != nil {
			temporary.Close()
			return err
		}
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Chmod(temporary.Name(), before.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chtimes(temporary.Name(), before.ModTime(), before.ModTime()); err != nil {
		return err
	}
	if now, err := os.Stat(path); err != nil || now.Size() != before.Size() || !now.ModTime().Equal(before.ModTime()) {
		return fmt.Errorf("%s is still in use", path)
	}
	return os.Rename(temporary.Name(), path)
}

// lastAnswer finds the last answer, who gave it, and the last Claude model before it.
func lastAnswer(chat []byte) (start int, line []byte, current, usual string) {
	for end := len(chat); end > 0; {
		begin := bytes.LastIndexByte(chat[:end-1], '\n') + 1
		model := answeredBy(chat[begin:end])
		if model != "" && current == "" {
			start, line, current = begin, chat[begin:end], model
		}
		if strings.HasPrefix(model, "claude-") {
			return start, line, current, model
		}
		end = begin
	}
	return start, line, current, reopenModel
}

// answeredBy is empty for everything but a model's answer, such as an error notice.
func answeredBy(line []byte) string {
	if !bytes.Contains(line, []byte(`"assistant"`)) {
		return ""
	}
	var entry struct {
		Type    string `json:"type"`
		Message struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "assistant" || strings.HasPrefix(entry.Message.Model, "<") {
		return ""
	}
	return entry.Message.Model
}
