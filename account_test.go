package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeOpenAI plays OpenAI's sign-in server and the browser. Each test bends one rule.
type fakeOpenAI struct {
	key       *rsa.PrivateKey
	signer    *rsa.PrivateKey
	claims    func(object)
	callback  func(url.Values)
	refresh   func(w http.ResponseWriter)
	scope     string
	nonce     string
	challenge string
	refreshes atomic.Int32
	revoked   atomic.Int32
}

func encode(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func signInSetup(t *testing.T) (*account, *fakeOpenAI) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeOpenAI{key: key, signer: key, scope: signInScopes}
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	folder := t.TempDir()
	account := &account{folder: filepath.Join(folder, "config"), codex: filepath.Join(folder, "auth.json"), sign: server.URL, openAI: server.URL + "/v1"}

	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(object{"keys": []object{{"kty": "RSA", "kid": "one", "n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes())}}})
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"models":[{"slug":"gpt-6.3-astra"},{"slug":"gpt-6.2-sol"}]}`)
	})
	mux.HandleFunc("POST /api/accounts/oauth/revoke", func(w http.ResponseWriter, r *http.Request) { fake.revoked.Add(1) })
	mux.HandleFunc("POST /api/accounts/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("grant_type") == "refresh_token" {
			count := fake.refreshes.Add(1)
			if fake.refresh != nil {
				fake.refresh(w)
				return
			}
			time.Sleep(20 * time.Millisecond)
			if want := fmt.Sprintf("refresh-%d", count-1); r.PostFormValue("refresh_token") != want {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"code":"refresh_token_reused"}}`)
				return
			}
			fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-%d","expires_in":3600}`, count, count)
			return
		}
		verifier := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if encode(verifier[:]) != fake.challenge || r.PostFormValue("client_id") != "oaiapp_1" {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		claims := object{"iss": server.URL, "aud": "oaiapp_1", "sub": "person", "email": "a@example.com", "nonce": fake.nonce, "exp": time.Now().Add(time.Hour).Unix()}
		if fake.claims != nil {
			fake.claims(claims)
		}
		encoded, _ := json.Marshal(claims)
		unsigned := encode([]byte(`{"alg":"RS256","kid":"one"}`)) + "." + encode(encoded)
		digest := sha256.Sum256([]byte(unsigned))
		signature, _ := rsa.SignPKCS1v15(rand.Reader, fake.signer, crypto.SHA256, digest[:])
		json.NewEncoder(w).Encode(object{"access_token": "access-0", "refresh_token": "refresh-0", "expires_in": 3600, "scope": fake.scope, "id_token": unsigned + "." + encode(signature)})
	})
	account.browser = func(address string) error {
		parsed, _ := url.Parse(address)
		asked := parsed.Query()
		fake.nonce, fake.challenge = asked.Get("nonce"), asked.Get("code_challenge")
		answer := url.Values{"code": {"code"}, "state": {asked.Get("state")}, "client_id": {"oaiapp_1"}}
		if fake.callback != nil {
			fake.callback(answer)
		}
		go func() {
			if response, err := http.Get(asked.Get("redirect_uri") + "?" + answer.Encode()); err == nil {
				response.Body.Close()
			}
		}()
		return nil
	}
	return account, fake
}

func TestSignInUsesThePlanAndKeepsItPrivate(t *testing.T) {
	account, fake := signInSetup(t)
	output := &strings.Builder{}
	if err := account.login(output); err != nil {
		t.Fatal(err)
	}
	expect(t, output.String(), "ChatGPT plan (a@example.com)", "Your plan includes: gpt-6.3-astra, gpt-6.2-sol.")
	got, err := account.credential()
	if err != nil || got.bearer != "access-0" || !got.plan {
		t.Error(got, err)
	}
	for _, name := range []string{"plan.json", "billing", "plan.lock"} {
		if info, err := os.Stat(filepath.Join(account.folder, name)); err != nil || info.Mode().Perm() != 0o600 {
			t.Error(name, "is not private", err)
		}
	}
	if strings.Contains(output.String(), "access-0") || strings.Contains(output.String(), "code_challenge") {
		t.Error("the output shows sign-in details")
	}

	if err := account.login(io.Discard); err != nil {
		t.Error("signing in again failed:", err)
	}
	first, _ := account.load()
	if err := account.logout(io.Discard); err != nil || fake.revoked.Load() != 1 {
		t.Error("sign-out was not sent to OpenAI", err)
	}
	last, _ := account.load()
	if last != (planSession{HostID: first.HostID}) || !strings.HasPrefix(last.HostID, "urn:uuid:") {
		t.Error("sign-out left something behind", last.ClientID, last.Email)
	}
	if _, err := account.credential(); err == nil {
		t.Error("still usable after sign-out")
	}
}

func TestForgedSignInsAreRefused(t *testing.T) {
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	signInLimit = 300 * time.Millisecond
	defer func() { signInLimit = 5 * time.Minute }()
	for name, bend := range map[string]func(*fakeOpenAI){
		"wrong state": func(f *fakeOpenAI) { f.callback = func(v url.Values) { v.Set("state", "guess") } },
		"declined": func(f *fakeOpenAI) {
			f.callback = func(v url.Values) { v.Del("code"); v.Set("error", "access_denied") }
		},
		"no client":      func(f *fakeOpenAI) { f.callback = func(v url.Values) { v.Del("client_id") } },
		"wrong signer":   func(f *fakeOpenAI) { f.signer = other },
		"wrong nonce":    func(f *fakeOpenAI) { f.claims = func(c object) { c["nonce"] = "old" } },
		"wrong audience": func(f *fakeOpenAI) { f.claims = func(c object) { c["aud"] = []string{"someone-else"} } },
		"wrong issuer":   func(f *fakeOpenAI) { f.claims = func(c object) { c["iss"] = "https://evil.example" } },
		"expired":        func(f *fakeOpenAI) { f.claims = func(c object) { c["exp"] = 1 } },
		"no plan use":    func(f *fakeOpenAI) { f.scope = "openid email" },
	} {
		account, fake := signInSetup(t)
		bend(fake)
		if err := account.login(io.Discard); err == nil {
			t.Errorf("%s: signed in", name)
		}
		if saved, _ := account.load(); saved.AccessToken != "" || account.billing() != billKey {
			t.Errorf("%s: something was kept", name)
		}
	}
}

func TestManySessionsRenewOnlyOnce(t *testing.T) {
	account, fake := signInSetup(t)
	if err := account.login(io.Discard); err != nil {
		t.Fatal(err)
	}
	saved, _ := account.load()
	saved.ExpiresAt = time.Now().Add(time.Minute)
	account.save(saved)
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() {
			if got, err := account.credential(); err != nil || got.bearer != "access-1" {
				t.Error(got.bearer, err)
			}
		})
	}
	group.Wait()
	if fake.refreshes.Load() != 1 {
		t.Errorf("renewed %d times", fake.refreshes.Load())
	}
}

func TestRenewalProblems(t *testing.T) {
	account, fake := signInSetup(t)
	if err := account.login(io.Discard); err != nil {
		t.Fatal(err)
	}
	expire := func(left time.Duration) {
		saved, _ := account.load()
		saved.ExpiresAt = time.Now().Add(left)
		account.save(saved)
	}
	fake.refresh = func(w http.ResponseWriter) { w.WriteHeader(503) }
	expire(time.Minute)
	if got, err := account.credential(); err != nil || got.bearer != "access-0" {
		t.Error("a short outage should not stop a token that still works", err)
	}
	expire(-time.Minute)
	if _, err := account.credential(); err == nil {
		t.Error("an expired token was used")
	}
	if saved, _ := account.load(); saved.RefreshToken == "" {
		t.Error("an outage signed the user out")
	}
	os.WriteFile(account.codex, []byte(`{"OPENAI_API_KEY":"paid-key"}`), 0o600)
	fake.refresh = func(w http.ResponseWriter) { w.WriteHeader(400); io.WriteString(w, `{"error":"invalid_grant"}`) }
	got, err := account.credential()
	if err == nil || got.bearer == "paid-key" {
		t.Error("it fell back to the paid key without asking")
	}
	if saved, _ := account.load(); saved.RefreshToken != "" {
		t.Error("a dead sign-in was kept")
	}
}

func TestSwitchingBilling(t *testing.T) {
	account, _ := signInSetup(t)
	if account.use(billPlan) == nil || account.use(billKey) == nil {
		t.Error("switched to something that is not set up")
	}
	os.WriteFile(account.codex, []byte(`{"OPENAI_API_KEY":"paid-key"}`), 0o600)
	if err := account.login(io.Discard); err != nil {
		t.Fatal(err)
	}
	for billing, want := range map[string]string{billKey: "paid-key", billPlan: "access-0"} {
		if err := account.use(billing); err != nil {
			t.Error(err)
		}
		if got, err := account.credential(); err != nil || got.bearer != want {
			t.Error(billing, got.bearer, err)
		}
	}
}

func TestStartModelAndSwitching(t *testing.T) {
	account, _ := signInSetup(t)
	if account.startModel() != "gpt-6.3-astra" || account.isOn("switch") {
		t.Error("wrong starting point")
	}
	if account.setStartModel("gtp-6") == nil {
		t.Error("a typo was accepted")
	}
	if err := account.setStartModel("fable"); err != nil || account.startModel() != "fable" {
		t.Error("not saved", err)
	}
}
