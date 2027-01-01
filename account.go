package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	billPlan  = "plan"
	billKey   = "key"
	usagePage = "https://chatgpt.com/settings/usage"
)

type credential struct {
	bearer string
	plan   bool
	fast   bool
}

// account knows how GPT usage is paid for: a ChatGPT plan or an API key.
type account struct {
	folder  string
	codex   string
	sign    string
	openAI  string
	browser func(url string) error
}

func newAccount(home string) *account {
	return &account{
		folder:  filepath.Join(home, ".config", "claudex"),
		codex:   filepath.Join(home, ".codex", "auth.json"),
		sign:    "https://auth.openai.com",
		openAI:  "https://api.openai.com/v1",
		browser: openBrowser,
	}
}

// credential is read for every request, so a switch also reaches open sessions.
// It never moves from one way of paying to the other by itself.
func (a *account) credential() (credential, error) {
	if a.billing() == billPlan {
		token, err := a.planToken()
		return credential{bearer: token, plan: true, fast: a.isOn("fast")}, err
	}
	key, err := a.key()
	return credential{bearer: key, fast: a.isOn("fast")}, err
}

func (a *account) billing() string {
	data, _ := os.ReadFile(filepath.Join(a.folder, "billing"))
	return cmp.Or(strings.TrimSpace(string(data)), billKey)
}

// key reuses the key Codex has saved, then falls back to our own key file.
func (a *account) key() (string, error) {
	if data, err := os.ReadFile(a.codex); err == nil {
		var auth struct {
			Key string `json:"OPENAI_API_KEY"`
		}
		if json.Unmarshal(data, &auth) == nil && auth.Key != "" {
			return auth.Key, nil
		}
	}
	data, _ := os.ReadFile(filepath.Join(a.folder, "key"))
	if key := strings.TrimSpace(string(data)); key != "" {
		return key, nil
	}
	return "", errors.New("no OpenAI API key found. Run claudex login to use your ChatGPT plan, or install.sh to add a key")
}

func (a *account) use(billing string) error {
	switch billing {
	case billPlan:
		if saved, err := a.load(); err != nil || saved.RefreshToken == "" {
			return errors.New("you are not signed in to ChatGPT. Run claudex login")
		}
	case billKey:
		if _, err := a.key(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("choose plan or key, not %q", billing)
	}
	return a.write("billing", []byte(billing+"\n"))
}

func (a *account) status() string {
	if a.billing() == billKey {
		return "GPT models use your OpenAI API key."
	}
	saved, _ := a.load()
	return fmt.Sprintf("GPT models use your ChatGPT plan (%s). Manage usage: %s", cmp.Or(saved.Email, "signed out"), usagePage)
}

// startModel is the model new sessions open on.
func (a *account) startModel() string {
	data, _ := os.ReadFile(filepath.Join(a.folder, "model"))
	return cmp.Or(strings.TrimSpace(string(data)), gptModels[0].ID)
}

func (a *account) setStartModel(name string) error {
	known := []string{"opus", "sonnet", "haiku", "fable"}
	for _, model := range gptModels {
		known = append(known, model.ID)
	}
	if !slices.Contains(known, name) && !strings.HasPrefix(name, "claude-") {
		return fmt.Errorf("unknown model %q. Choose one of: %s", name, strings.Join(known, ", "))
	}
	return a.write("model", []byte(name+"\n"))
}

// isOn reads "switch" and "fast". Both are off until asked for, because they can cost more.
func (a *account) isOn(name string) bool {
	data, _ := os.ReadFile(filepath.Join(a.folder, name))
	return strings.TrimSpace(string(data)) == "on"
}

// write replaces the file in one step, readable only by its owner.
func (a *account) write(name string, data []byte) error {
	if err := os.MkdirAll(a.folder, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(a.folder, name+".*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(a.folder, name))
}
