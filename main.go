// claudex runs Claude Code with Claude and GPT models side by side. It serves the
// Anthropic Messages API on a private local port, passes Claude requests to
// Anthropic untouched, translates GPT requests to the OpenAI Responses API, and
// lives only as long as the Claude Code session it starts.
package main

import (
	"cmp"
	"context"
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
	"strconv"
	"strings"
	"syscall"
	"time"
)

type agent struct {
	Description string   `json:"description"`
	Prompt      string   `json:"prompt"`
	Model       string   `json:"model"`
	Disallowed  []string `json:"disallowedTools,omitempty"`
}

// The Agent tool only accepts Claude names, so GPT needs agents of its own.
func gptAgents() map[string]agent {
	return map[string]agent{
		"gpt-discovery": {
			Description: "Explores code, docs and the web on a GPT model and reports what it found. Has no file editing tools. Use it for discovery before building.",
			Prompt:      "Explore what you are asked about and report the facts the caller needs, with file paths and line numbers. Separate what you checked from what you infer. Do not change anything.",
			Model:       gptModels[0].ID,
			Disallowed:  []string{"Edit", "Write", "NotebookEdit", "Agent"},
		},
		"gpt-worker": {
			Description: "Carries out one self-contained task on a GPT model, including editing files and running commands.",
			Prompt:      "Do the task you are given, check that it works, and report what you changed and what you could not verify.",
			Model:       gptModels[0].ID,
			Disallowed:  []string{"Agent"},
		},
	}
}

// backupModels are tried in order when a model is out of usage. The first one covers
// Claude and the second covers GPT.
func backupModels() []string {
	return []string{gptModels[0].ID, "opus"}
}

// claudeArgs sets the first model and adds the GPT rows and agents, unless the caller
// passes the same option, because Claude Code would only keep one of the two.
func claudeArgs(args []string, baseURL, start string, switching bool) []string {
	given := func(option string) bool {
		return slices.ContainsFunc(args, func(arg string) bool { return arg == option || strings.HasPrefix(arg, option+"=") })
	}
	added := []string{}
	if !given("--settings") {
		check := object{
			"type": "http", "url": baseURL + checkPath, "timeout": 60,
			"headers": object{tokenHeader: "$" + tokenVariable}, "allowedEnvVars": []string{tokenVariable},
		}
		settings := object{
			"model": start, "modelPicker": object{"options": gptModels},
			"hooks": object{"PreToolUse": []object{{"hooks": []object{check}}}},
		}
		if switching {
			settings["fallbackModel"] = backupModels()
		}
		encoded, _ := json.Marshal(settings)
		added = append(added, "--settings", string(encoded))
	}
	if !given("--agents") {
		agents, _ := json.Marshal(gptAgents())
		added = append(added, "--agents", string(agents))
	}
	return append(added, args...)
}

// longContext is where OpenAI starts to charge more for the whole request, so GPT chats
// stay below it unless asked. Claude Code applies it only to models it does not know.
const longContext = 272_000

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "claudex:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func run(args []string) (int, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, err
	}
	account := newAccount(home)
	account.useSavedModels()
	if handled, err := accountCommand(account, args); handled {
		return 0, err
	}
	paying, err := account.credential()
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
	start, switching := account.startModel(), account.isOn("switch")
	signedOut := claudeSignedOut(claude)
	if signedOut {
		start, switching = cmp.Or(gptOnly(start), gptModels[0].ID), false
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	secret := make([]byte, 24)
	rand.Read(secret)
	token := hex.EncodeToString(secret)

	proxy := newProxy(account.credential, token, account.openAI+"/responses", "https://api.anthropic.com", switching)
	proxy.record, proxy.signedOut = account.record, signedOut
	server := &http.Server{
		Handler:           proxy,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go server.Serve(listener)
	go account.refreshModels(paying)

	baseURL := "http://" + listener.Addr().String()
	command := exec.Command(claude, claudeArgs(args, baseURL, start, switching)...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.Env = claudeEnv(os.Environ(), baseURL, token)
	if signedOut {
		command.Env = append(command.Env, gptOnlyEnv()...)
	}

	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	restoreDefault := guardDefault(settingsFiles(home)[0])
	if err := command.Start(); err != nil {
		return 0, err
	}
	go repeat(time.Second, restoreDefault)
	go func() {
		for received := range signals {
			// The terminal already sends Ctrl-C and Ctrl-\ to Claude Code directly.
			if received == syscall.SIGTERM || received == syscall.SIGHUP {
				command.Process.Signal(received)
			}
		}
	}()

	err = command.Wait()
	restoreDefault()
	if !signedOut {
		reopenOnClaude(filepath.Join(filepath.Dir(settingsFiles(home)[0]), "projects"), proxy.gptSessions())
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, err
	}
	if status, ok := command.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal()), nil
	}
	return command.ProcessState.ExitCode(), nil
}

func accountCommand(account *account, args []string) (bool, error) {
	switch {
	case slices.Equal(args, []string{"login"}):
		return true, account.login(os.Stdout)
	case slices.Equal(args, []string{"logout"}):
		return true, account.logout(os.Stdout)
	case len(args) == 2 && args[0] == "use" && (args[1] == billPlan || args[1] == billKey):
		if err := account.use(args[1]); err != nil {
			return true, err
		}
	case len(args) == 2 && args[0] == "default":
		if err := account.setStartModel(args[1]); err != nil {
			return true, err
		}
		fmt.Println("New sessions start on", args[1]+".")
		return true, nil
	case len(args) == 2 && args[0] == "switch" && (args[1] == "on" || args[1] == "off"):
		if err := account.write("switch", []byte(args[1]+"\n")); err != nil {
			return true, err
		}
		if args[1] == "off" {
			fmt.Println("When a model runs out of usage, new sessions stop and tell you.")
			return true, nil
		}
		fmt.Println("When Claude runs out of usage, new sessions continue on", backupModels()[0]+", and when GPT runs out, on", backupModels()[1]+".")
	case len(args) == 2 && args[0] == "fast" && (args[1] == "on" || args[1] == "off"):
		if err := account.write("fast", []byte(args[1]+"\n")); err != nil {
			return true, err
		}
		if args[1] == "off" {
			fmt.Println("GPT runs at normal speed, also in open chats.")
			return true, nil
		}
		fmt.Println("GPT runs in OpenAI's fast mode, also in open chats. An API key pays double for it.")
		if account.billing() == billPlan {
			fmt.Println("OpenAI does not say if ChatGPT plans allow it. If yours does not, you get normal speed.")
		}
		return true, nil
	case slices.Equal(args, []string{"usage"}):
		account.showUsage(os.Stdout, time.Now())
		return true, nil
	case !slices.Equal(args, []string{"use"}):
		return false, nil
	}
	fmt.Println(account.status())
	return true, nil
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

// withoutGateway drops what would send Claude Code somewhere other than Anthropic.
func withoutGateway(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		return strings.HasPrefix(entry, "ANTHROPIC_BASE_URL=") || strings.HasPrefix(entry, "ANTHROPIC_AUTH_TOKEN=") || strings.HasPrefix(entry, "CLAUDE_CODE_USE_")
	})
}

// claudeEnv keeps the user's own Claude login, which Claude Code still uses because
// only the address changes. Credentials meant for another gateway are dropped.
func claudeEnv(current []string, baseURL, token string) []string {
	headers := tokenHeader + ": " + token
	env := []string{}
	for _, setting := range []string{
		// Claude Code can pick its older, flickering screen mode when it runs this way.
		"CLAUDE_CODE_NO_FLICKER=1",
		"CLAUDE_CODE_AUTO_MODE_MODEL=" + safetyModel,
	} {
		name, _, _ := strings.Cut(setting, "=")
		if !slices.ContainsFunc(current, func(entry string) bool { return strings.HasPrefix(entry, name+"=") }) {
			env = append(env, setting)
		}
	}
	for _, entry := range bypassProxy(withoutGateway(current)) {
		if existing, ok := strings.CutPrefix(entry, "ANTHROPIC_CUSTOM_HEADERS="); ok {
			headers = strings.TrimSpace(existing + "\n" + headers)
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"ANTHROPIC_BASE_URL="+baseURL,
		"ANTHROPIC_CUSTOM_HEADERS="+headers,
		tokenVariable+"="+token,
		"CLAUDE_CODE_MAX_CONTEXT_TOKENS="+strconv.Itoa(longContext),
		"ENABLE_TOOL_SEARCH=true",
	)
}

// claudeSignedOut is true only if Claude Code says so itself.
func claudeSignedOut(claude string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, claude, "auth", "status")
	command.Env = withoutGateway(os.Environ())
	answer, _ := command.Output()
	var status struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	return json.Unmarshal(answer, &status) == nil && status.LoggedIn != nil && !*status.LoggedIn
}

func gptOnly(model string) string {
	if isGPT(model) {
		return model
	}
	return ""
}

// gptOnlyEnv lets Claude Code run without a Claude login. It wants some credential, which
// never leaves this Mac, and GPT stands in for the Claude names that agents and
// background jobs ask for.
func gptOnlyEnv() []string {
	env := []string{"ANTHROPIC_AUTH_TOKEN=not-signed-in"}
	for name, model := range map[string]pickerRow{
		"FABLE": gptModels[0], "OPUS": gptModels[0], "SONNET": gptFamily("sol"), "HAIKU": gptFamily("luna"),
	} {
		setting := "ANTHROPIC_DEFAULT_" + name + "_MODEL"
		env = append(env, setting+"="+model.ID, setting+"_NAME="+model.Label, setting+"_DESCRIPTION="+model.Description)
	}
	return env
}
