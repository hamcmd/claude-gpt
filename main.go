// claude-gpt runs Claude Code on OpenAI models. It serves the Anthropic Messages
// API on a private local port, translates each request to the OpenAI Responses
// API, and lives only as long as the Claude Code session it starts.
package main

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The opus/sonnet/haiku names stay in use so /model never saves a GPT name into
// the settings that plain claude shares. "[1m]" gives that choice a 1M window.
var models = map[string]string{
	"FABLE":  "gpt-6.3-astra[1m]",
	"OPUS":   "gpt-6.3-astra",
	"SONNET": "gpt-6.2-sol",
	"HAIKU":  "gpt-6-luna",
}

// resolveModel covers agents and settings that name a full Claude model.
func resolveModel(name string) string {
	if strings.HasPrefix(name, "claude-") {
		resolved := models["OPUS"]
		for alias, model := range models {
			if strings.Contains(name, strings.ToLower(alias)) {
				resolved = model
			}
		}
		name = resolved
	}
	return strings.TrimSuffix(name, "[1m]")
}

// OpenAI doubles the input price of the whole request above this many tokens.
const contextTokens = "272000"

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "claude-gpt:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func run(args []string) (int, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, err
	}
	key, err := loadKey(home)
	if err != nil {
		return 0, err
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		return 0, errors.New("claude is not installed or not on your PATH")
	}
	if err := checkSettings(settingsFiles(home)...); err != nil {
		return 0, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	secret := make([]byte, 24)
	rand.Read(secret)
	token := hex.EncodeToString(secret)

	server := &http.Server{
		Handler:           newProxy(key, token, "https://api.openai.com/v1/responses"),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go server.Serve(listener)

	command := exec.Command(claude, args...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.Env = claudeEnv(os.Environ(), "http://"+listener.Addr().String(), token)

	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	if err := command.Start(); err != nil {
		return 0, err
	}
	go func() {
		for received := range signals {
			// The terminal already sends Ctrl-C and Ctrl-\ to Claude Code directly.
			if received == syscall.SIGTERM || received == syscall.SIGHUP {
				command.Process.Signal(received)
			}
		}
	}()

	err = command.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, err
	}
	if status, ok := command.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal()), nil
	}
	return command.ProcessState.ExitCode(), nil
}

// loadKey reuses the key Codex has saved, then falls back to our own key file.
func loadKey(home string) (string, error) {
	if data, err := os.ReadFile(filepath.Join(home, ".codex", "auth.json")); err == nil {
		var auth struct {
			Key string `json:"OPENAI_API_KEY"`
		}
		if json.Unmarshal(data, &auth) == nil && auth.Key != "" {
			return auth.Key, nil
		}
	}
	path := filepath.Join(home, ".config", "claude-gpt", "key")
	if data, err := os.ReadFile(path); err == nil {
		if key := strings.TrimSpace(string(data)); key != "" {
			return key, nil
		}
	}
	return "", fmt.Errorf("no OpenAI API key in ~/.codex/auth.json or %s. Run install.sh to add one", path)
}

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
			return fmt.Errorf("%s sets ANTHROPIC_BASE_URL, which would send this chat there instead of OpenAI. Remove it first", path)
		}
	}
	return nil
}

// bypassProxy keeps the chat off any web proxy on its way to our local port.
func bypassProxy(env []string) []string {
	values := map[string]string{}
	others := []string{}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if name == "NO_PROXY" || name == "no_proxy" {
			values[name] = value
		} else {
			others = append(others, entry)
		}
	}
	for name, fallback := range map[string]string{"NO_PROXY": "no_proxy", "no_proxy": "NO_PROXY"} {
		value := "127.0.0.1"
		if existing := cmp.Or(values[name], values[fallback]); existing != "" {
			value = existing + "," + value
		}
		others = append(others, name+"="+value)
	}
	return others
}

func claudeEnv(current []string, baseURL, token string) []string {
	dropped := []string{"ANTHROPIC_", "CLAUDE_CODE_USE_", "CLAUDE_CODE_OAUTH_TOKEN="}
	env := []string{}
	// Claude Code can pick its older, flickering screen mode when it runs this way.
	if !slices.ContainsFunc(current, func(entry string) bool { return strings.HasPrefix(entry, "CLAUDE_CODE_NO_FLICKER=") }) {
		env = append(env, "CLAUDE_CODE_NO_FLICKER=1")
	}
	for _, entry := range bypassProxy(current) {
		keep := true
		for _, prefix := range dropped {
			keep = keep && !strings.HasPrefix(entry, prefix)
		}
		if keep {
			env = append(env, entry)
		}
	}
	for alias, model := range models {
		variable := "ANTHROPIC_DEFAULT_" + alias + "_MODEL"
		label := alias[:1] + strings.ToLower(alias[1:])
		name, large := strings.CutSuffix(model, "[1m]")
		description := "272k context, runs in place of " + label
		if large {
			name += " 1M"
			description = "1M context, costs double above 272k tokens, runs in place of " + label
		}
		env = append(env,
			variable+"="+model,
			variable+"_NAME="+name+" ("+label+")",
			variable+"_DESCRIPTION="+description,
		)
	}
	return append(env,
		"ANTHROPIC_BASE_URL="+baseURL,
		"ANTHROPIC_AUTH_TOKEN="+token,
		"CLAUDE_CODE_MAX_CONTEXT_TOKENS="+contextTokens,
		"ANTHROPIC_DEFAULT_MODEL=opus",
		"CLAUDE_CODE_ATTRIBUTION_HEADER=0",
		"ENABLE_TOOL_SEARCH=true",
	)
}
