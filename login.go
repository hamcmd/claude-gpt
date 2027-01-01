package main

import (
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// This is OpenAI's "Sign in with ChatGPT" flow for open-source apps:
// https://developers.openai.com/siwc/token-sharing-open-source
const (
	planScope    = "chatgpt.tokens.use.direct"
	signInScopes = "openid profile email offline_access resource.invoke " + planScope
	planResource = "https://api.openai.com/v1"
	refreshEarly = 5 * time.Minute
)

var (
	signInLimit = 5 * time.Minute
	signInHTTP  = &http.Client{Timeout: 30 * time.Second, CheckRedirect: stopRedirect}
)

type planSession struct {
	HostID       string    `json:"ext_agent_host_id"`
	ClientID     string    `json:"client_id,omitempty"`
	Subject      string    `json:"subject,omitempty"`
	Email        string    `json:"email,omitempty"`
	AccessToken  string    `json:"access_token,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitzero"`
}

type tokenReply struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	IDToken      string          `json:"id_token"`
	ExpiresIn    int             `json:"expires_in"`
	Scope        string          `json:"scope"`
	Error        json.RawMessage `json:"error"`
}

type idClaims struct {
	Issuer   string          `json:"iss"`
	Subject  string          `json:"sub"`
	Audience json.RawMessage `json:"aud"`
	Expires  int64           `json:"exp"`
	Nonce    string          `json:"nonce"`
	Email    string          `json:"email"`
}

func (a *account) load() (planSession, error) {
	var saved planSession
	data, err := os.ReadFile(filepath.Join(a.folder, "plan.json"))
	if err != nil {
		return saved, err
	}
	return saved, json.Unmarshal(data, &saved)
}

func (a *account) save(session planSession) error {
	data, err := json.Marshal(session)
	if err != nil {
		return err
	}
	return a.write("plan.json", data)
}

// lock stops two sessions from using the same one-time refresh token.
func (a *account) lock() (func(), error) {
	if err := os.MkdirAll(a.folder, 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(a.folder, "plan.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}

func (a *account) planToken() (string, error) {
	signedOut := errors.New("your ChatGPT sign-in has ended. Run claude-gpt login, or claude-gpt use key")
	saved, err := a.load()
	if err == nil && saved.AccessToken != "" && time.Until(saved.ExpiresAt) > refreshEarly {
		return saved.AccessToken, nil
	}
	unlock, err := a.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	saved, err = a.load()
	if err != nil || saved.RefreshToken == "" {
		return "", signedOut
	}
	if time.Until(saved.ExpiresAt) > refreshEarly {
		return saved.AccessToken, nil
	}

	reply, err := a.tokens(url.Values{
		"grant_type": {"refresh_token"}, "client_id": {saved.ClientID},
		"refresh_token": {saved.RefreshToken}, "resource": {planResource},
	})
	var refused refusedError
	switch {
	case errors.As(err, &refused) && refused.final():
		saved.AccessToken, saved.RefreshToken = "", ""
		return "", errors.Join(signedOut, a.save(saved))
	case err != nil && time.Now().Before(saved.ExpiresAt):
		return saved.AccessToken, nil
	case err != nil:
		return "", fmt.Errorf("could not renew your ChatGPT sign-in: %w", err)
	}
	saved.keep(reply)
	return saved.AccessToken, a.save(saved)
}

func (s *planSession) keep(reply tokenReply) {
	s.AccessToken = reply.AccessToken
	s.RefreshToken = cmp.Or(reply.RefreshToken, s.RefreshToken)
	s.ExpiresAt = time.Now().Add(time.Duration(reply.ExpiresIn) * time.Second)
}

// refusedError carries only OpenAI's error code, so no token can end up in a message.
type refusedError struct {
	status int
	code   string
}

func (e refusedError) Error() string {
	return fmt.Sprintf("OpenAI sign-in returned status %d %s", e.status, e.code)
}

func (e refusedError) final() bool {
	return slices.Contains([]string{
		"invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired",
		"refresh_token_invalidated", "refresh_token_reused",
	}, e.code)
}

func (a *account) tokens(form url.Values) (tokenReply, error) {
	var reply tokenReply
	response, err := signInHTTP.PostForm(a.sign+"/api/accounts/oauth/token", form)
	if err != nil {
		return reply, errors.New("could not reach OpenAI to sign in")
	}
	defer response.Body.Close()
	err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&reply)
	if response.StatusCode != http.StatusOK {
		var code string
		var detail struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(reply.Error, &code) != nil {
			json.Unmarshal(reply.Error, &detail)
		}
		return reply, refusedError{response.StatusCode, cmp.Or(code, detail.Code)}
	}
	if err != nil || reply.AccessToken == "" || reply.ExpiresIn <= 0 {
		return reply, errors.New("OpenAI sent a sign-in reply that could not be read")
	}
	return reply, nil
}

func random() string {
	secret := make([]byte, 32)
	rand.Read(secret)
	return base64.RawURLEncoding.EncodeToString(secret)
}

func openBrowser(address string) error {
	return exec.Command("/usr/bin/open", address).Run()
}

func (a *account) login(output io.Writer) error {
	unlock, err := a.lock()
	if err != nil {
		return err
	}
	saved, _ := a.load()
	if saved.HostID == "" {
		id := make([]byte, 16)
		rand.Read(id)
		id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
		saved.HostID = fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
		err = a.save(saved)
	}
	unlock()
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	callback := "http://" + listener.Addr().String() + "/auth/callback"
	state, nonce, verifier := random(), random(), random()
	challenge := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"client_id": {cmp.Or(saved.ClientID, "dynamic_agent_client")}, "ext_agent_host_id": {saved.HostID},
		"response_type": {"code"}, "redirect_uri": {callback}, "scope": {signInScopes}, "resource": {planResource},
		"state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	if saved.ClientID == "" {
		query.Set("agent_name_hint", "claude-gpt")
	} else if saved.Email != "" {
		query.Set("login_hint", saved.Email)
	}

	answers := make(chan url.Values, 1)
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: callbackPage(state, answers)}
	go server.Serve(listener)
	address := a.sign + "/api/accounts/authorize?" + query.Encode()
	fmt.Fprintln(output, "Opening your browser to sign in with ChatGPT...")
	if a.browser(address) != nil {
		fmt.Fprintln(output, "Could not open it. Open this address yourself:\n"+address)
	}

	var answer url.Values
	select {
	case answer = <-answers:
	case <-time.After(signInLimit):
		return errors.New("nobody finished the sign-in in time. Run claude-gpt login to try again")
	}
	// Lets the browser receive its page before the program exits.
	ending, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	server.Shutdown(ending)

	if answer.Get("code") == "" {
		return fmt.Errorf("ChatGPT sign-in was not approved (%q)", answer.Get("error"))
	}
	issued := answer.Get("client_id")
	if saved.ClientID != "" && issued != "" && issued != saved.ClientID || saved.ClientID == "" && issued == "" {
		return errors.New("OpenAI answered for a different app registration. Run claude-gpt logout, then login again")
	}
	saved.ClientID = cmp.Or(saved.ClientID, issued)
	reply, err := a.tokens(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {saved.ClientID}, "code": {answer.Get("code")},
		"code_verifier": {verifier}, "redirect_uri": {callback}, "resource": {planResource},
	})
	if err != nil {
		return err
	}
	claims, err := a.verify(reply.IDToken, saved.ClientID, nonce)
	if err != nil {
		return err
	}
	if saved.Subject != "" && saved.Subject != claims.Subject {
		return errors.New("that is a different ChatGPT account. Run claude-gpt logout first to switch accounts")
	}
	if !slices.Contains(strings.Fields(reply.Scope), planScope) {
		return errors.New("ChatGPT signed you in but did not allow plan usage. Allow it in the browser, or run claude-gpt use key")
	}
	saved.Subject, saved.Email = claims.Subject, claims.Email
	saved.keep(reply)

	unlock, err = a.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := a.save(saved); err != nil {
		return err
	}
	if err := a.use(billPlan); err != nil {
		return err
	}
	fmt.Fprintln(output, a.status())
	a.warnMissing(output, saved.AccessToken)
	return nil
}

func callbackPage(state string, answers chan<- url.Values) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/callback", func(w http.ResponseWriter, r *http.Request) {
		answer := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(answer.Get("state")), []byte(state)) != 1 {
			http.Error(w, "This sign-in does not match the one claude-gpt started.", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		io.WriteString(w, "You can close this tab and go back to your terminal.")
		select {
		case answers <- answer:
		default:
		}
	})
	return mux
}

// verify checks that OpenAI signed this identity, for this app and this sign-in.
func (a *account) verify(token, clientID, nonce string) (idClaims, error) {
	var claims idClaims
	bad := errors.New("OpenAI's sign-in reply failed its identity check")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, bad
	}
	var header struct {
		Algorithm string `json:"alg"`
		KeyID     string `json:"kid"`
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || decodePart(parts[0], &header) != nil || decodePart(parts[1], &claims) != nil || header.Algorithm != "RS256" {
		return claims, bad
	}

	response, err := signInHTTP.Get(a.sign + "/.well-known/jwks.json")
	if err != nil {
		return claims, errors.New("could not reach OpenAI to check the sign-in")
	}
	defer response.Body.Close()
	var published struct {
		Keys []struct {
			Kind     string `json:"kty"`
			ID       string `json:"kid"`
			Modulus  string `json:"n"`
			Exponent string `json:"e"`
		} `json:"keys"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&published) != nil {
		return claims, bad
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	signed := false
	for _, key := range published.Keys {
		modulus, err := base64.RawURLEncoding.DecodeString(key.Modulus)
		exponent, err2 := base64.RawURLEncoding.DecodeString(key.Exponent)
		if key.Kind != "RSA" || key.ID != header.KeyID || err != nil || err2 != nil || len(exponent) > 4 {
			continue
		}
		public := &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: int(new(big.Int).SetBytes(exponent).Int64())}
		signed = signed || rsa.VerifyPKCS1v15(public, crypto.SHA256, digest[:], signature) == nil
	}

	var audiences []string
	if json.Unmarshal(claims.Audience, &audiences) != nil {
		audiences = make([]string, 1)
		json.Unmarshal(claims.Audience, &audiences[0])
	}
	if !signed || claims.Issuer != a.sign || !slices.Contains(audiences, clientID) || claims.Nonce != nonce ||
		claims.Subject == "" || time.Now().Unix() >= claims.Expires {
		return claims, bad
	}
	return claims, nil
}

func decodePart(part string, into any) error {
	data, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}

// warnMissing names models this ChatGPT plan does not offer.
func (a *account) warnMissing(output io.Writer, token string) {
	request, err := http.NewRequest("GET", a.openAI+"/models", nil)
	if err != nil {
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := signInHTTP.Do(request)
	if err != nil {
		return
	}
	defer response.Body.Close()
	var list struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&list) != nil || len(list.Models) == 0 {
		fmt.Fprintln(output, "Could not check which models your plan includes.")
		return
	}
	offered := map[string]bool{}
	for _, model := range list.Models {
		offered[model.Slug] = true
	}
	for _, model := range gptModels {
		if name := resolveModel(model.ID); !offered[name] {
			fmt.Fprintln(output, "Your plan does not list", name+".")
			offered[name] = true
		}
	}
}

// logout ends the session at OpenAI and forgets it here. The machine ID stays.
func (a *account) logout(output io.Writer) error {
	unlock, err := a.lock()
	if err != nil {
		return err
	}
	defer unlock()
	saved, err := a.load()
	if err != nil || saved.ClientID == "" {
		fmt.Fprintln(output, "You are not signed in to ChatGPT.")
		return nil
	}
	revoked := saved.RefreshToken == ""
	if !revoked {
		response, err := signInHTTP.PostForm(a.sign+"/api/accounts/oauth/revoke", url.Values{
			"token": {saved.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {saved.ClientID},
		})
		if err == nil {
			response.Body.Close()
			revoked = response.StatusCode == http.StatusOK
		}
	}
	if err := a.save(planSession{HostID: saved.HostID}); err != nil {
		return err
	}
	fmt.Fprintln(output, "Signed out of ChatGPT on this Mac. To keep using GPT models, run claude-gpt use key or claude-gpt login.")
	if !revoked {
		fmt.Fprintln(output, "OpenAI did not confirm it. Disconnect claude-gpt in ChatGPT settings to be sure.")
	}
	return nil
}
