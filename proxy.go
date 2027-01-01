package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const pingInterval = 15 * time.Second

// Our pings hide a dead connection from Claude Code, so silence is limited here.
var idleLimit = 5 * time.Minute

// tokenHeader proves a request comes from our own Claude Code. It stays separate from
// Authorization, which carries the user's Claude login.
const tokenHeader = "X-Claudex-Token"

type proxy struct {
	credential func() (credential, error)
	token      string
	openAI     string
	client     *http.Client
	claude     *httputil.ReverseProxy
	log        *log.Logger
	askClaude  func(ctx context.Context, rules, question string) (string, error)
	record     func(usageEntry)
	signedOut  bool        // nobody is signed in to Claude
	sessions   sync.Map    // the chats GPT answered in
	unreviewed atomic.Bool // Claude Code last asked Claude without Anthropic's safety check
}

// newProxy logs request shapes, never content, to the file named in CLAUDEX_LOG.
func newProxy(credential func() (credential, error), token, openAI, anthropic string, switching bool) *proxy {
	output := io.Discard
	if path := os.Getenv("CLAUDEX_LOG"); path != "" {
		if file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil && file.Chmod(0o600) == nil {
			output = file
		}
	}
	// The pings notice a connection that died while the Mac slept.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = idleLimit
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: pingInterval, PingTimeout: pingInterval}
	p := &proxy{
		credential: credential, token: token, openAI: openAI,
		client: &http.Client{Transport: transport, CheckRedirect: stopRedirect},
		log:    log.New(output, "", log.LstdFlags), askClaude: askClaudeCode, record: func(usageEntry) {},
	}
	target, err := url.Parse(anthropic)
	if err != nil {
		panic(err)
	}
	p.claude = &httputil.ReverseProxy{
		Rewrite:       func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, 502, "api_error", "could not reach Anthropic: "+err.Error())
		},
	}
	if switching {
		p.claude.ModifyResponse = offerBackup
	}
	return p
}

// offerBackup rewords a used-up Claude plan, because Claude Code moves to a backup
// model when a gateway is out of funds but not on a rate limit.
func offerBackup(response *http.Response) error {
	if response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Anthropic-Ratelimit-Unified-Status") != "rejected" {
		return nil
	}
	message := "Your Claude usage limit is reached."
	if reset, err := strconv.ParseInt(response.Header.Get("Anthropic-Ratelimit-Unified-Reset"), 10, 64); err == nil {
		message += " It resets " + time.Unix(reset, 0).Format("Mon 15:04") + "."
	}
	body, err := json.Marshal(usedUp(message))
	if err != nil {
		return err
	}
	response.Body.Close()
	response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	response.StatusCode, response.Status = http.StatusPaymentRequired, ""
	response.Header = http.Header{"Content-Type": {"application/json"}, "X-Should-Retry": {"false"}, "Content-Length": {strconv.Itoa(len(body))}}
	return nil
}

func (p *proxy) gptSessions() []string {
	sessions := []string{}
	p.sessions.Range(func(session, _ any) bool {
		sessions = append(sessions, session.(string))
		return true
	})
	return sessions
}

// ServeHTTP sends GPT requests to OpenAI and everything else to Anthropic as it came.
func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(tokenHeader)), []byte(p.token)) != 1 {
		writeError(w, 401, "authentication_error", "wrong local token")
		return
	}
	r.Header.Del(tokenHeader)
	if r.URL.Path == checkPath {
		p.check(w, r)
		return
	}
	if r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/v1/messages") {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, 400, "invalid_request_error", err.Error())
			return
		}
		var head struct {
			Model  string          `json:"model"`
			Review json.RawMessage `json:"safeguards"`
			Tools  json.RawMessage `json:"tools"`
		}
		json.Unmarshal(body, &head)
		if isGPT(head.Model) {
			if r.URL.Path != "/v1/messages" {
				writeError(w, 404, "not_found_error", "OpenAI models have no such endpoint")
				return
			}
			p.messages(w, r, body)
			return
		}
		p.log.Printf("model=%q to=anthropic path=%q reviewed=%t bytes=%d", head.Model, r.URL.Path, head.Review != nil, len(body))
		if head.Tools != nil && r.URL.Path == "/v1/messages" {
			p.unreviewed.Store(head.Review == nil)
		}
		body = withoutGPTReasoning(body)
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	}
	if p.signedOut {
		w.Header().Set("X-Should-Retry", "false")
		writeError(w, 401, "authentication_error", "You are not signed in to Claude. Pick a GPT model in /model, or run claude auth login and start claudex again")
		return
	}
	p.claude.ServeHTTP(w, r)
}

// withoutGPTReasoning removes GPT's encrypted thinking, which Anthropic cannot read
// and would reject. Every other byte stays, so caching and signatures still match.
func withoutGPTReasoning(body []byte) []byte {
	mark := []byte(`"` + signaturePrefix)
	if !bytes.Contains(body, mark) {
		return body
	}
	var request struct {
		Messages json.RawMessage `json:"messages"`
	}
	var messages []json.RawMessage
	if json.Unmarshal(body, &request) != nil || json.Unmarshal(request.Messages, &messages) != nil {
		return body
	}
	kept := [][]byte{}
	for _, raw := range messages {
		var message struct {
			Content json.RawMessage `json:"content"`
		}
		var content []json.RawMessage
		if !bytes.Contains(raw, mark) || json.Unmarshal(raw, &message) != nil || json.Unmarshal(message.Content, &content) != nil {
			kept = append(kept, raw)
			continue
		}
		others := [][]byte{}
		for _, part := range content {
			var block struct {
				Type      string `json:"type"`
				Signature string `json:"signature"`
			}
			json.Unmarshal(part, &block)
			if block.Type != "thinking" || !strings.HasPrefix(block.Signature, signaturePrefix) {
				others = append(others, part)
			}
		}
		if len(others) > 0 {
			kept = append(kept, bytes.Replace(raw, message.Content, joinJSON(others), 1))
		}
	}
	return bytes.Replace(body, request.Messages, joinJSON(kept), 1)
}

func joinJSON(items [][]byte) []byte {
	return slices.Concat([]byte("["), bytes.Join(items, []byte(",")), []byte("]"))
}

// stopRedirect makes sure a conversation only ever goes to OpenAI's own address.
func stopRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (p *proxy) messages(w http.ResponseWriter, r *http.Request, received []byte) {
	var request messagesRequest
	if err := json.Unmarshal(received, &request); err != nil {
		writeError(w, 400, "invalid_request_error", err.Error())
		return
	}
	if request.Thread.Type == "continue" {
		// Only the newest messages were sent. This wording makes Claude Code resend all.
		writeError(w, 400, "invalid_request_error", "capability_rejected: beta_header:message-threads-2026-08-12")
		return
	}
	request.Model = resolveModel(request.Model)

	credential, err := p.credential()
	if err != nil {
		w.Header().Set("X-Should-Retry", "false")
		writeError(w, 401, "authentication_error", err.Error())
		return
	}
	session := r.Header.Get("X-Claude-Code-Session-Id")
	p.sessions.Store(session, true)
	converted := convertRequest(request, session)
	tools, _ := converted["tools"].([]object)
	if credential.plan {
		shapeForPlan(converted)
	}
	// An OpenAI project can have fast mode as its own default, so a key has to ask for
	// normal speed. Plans have no such setting and may refuse the question.
	normal := func() {
		delete(converted, "service_tier")
		if !credential.plan {
			converted["service_tier"] = "default"
		}
	}
	normal()
	if credential.fast {
		converted["service_tier"] = "fast"
	}
	response, size, err := p.send(r.Context(), credential.bearer, converted)
	if err == nil && credential.fast && refusesFast(response) {
		response.Body.Close()
		normal()
		response, size, err = p.send(r.Context(), credential.bearer, converted)
	}
	if err != nil {
		writeError(w, 502, "api_error", "could not reach OpenAI: "+err.Error())
		return
	}
	defer response.Body.Close()

	w.Header().Set("Request-Id", response.Header.Get("X-Request-Id"))
	reasoning := converted["reasoning"].(object)
	shape := fmt.Sprintf("model=%q plan=%t effort=%q tools=%d/%d messages=%d bytes=%d",
		request.Model, credential.plan, reasoning["effort"], len(tools), len(request.Tools), len(request.Messages), size)
	if response.StatusCode != http.StatusOK {
		var wrapper struct {
			Error  openAIError `json:"error"`
			Detail string      `json:"detail"`
		}
		data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		json.Unmarshal(data, &wrapper)
		wrapper.Error.Message = cmp.Or(wrapper.Error.Message, wrapper.Detail)
		status, kind, message := describeError(response.StatusCode, wrapper.Error)
		if status < 400 {
			status = http.StatusBadGateway
		}
		p.log.Printf("%s status=%d code=%q", shape, response.StatusCode, wrapper.Error.Code)
		if after := response.Header.Get("Retry-After"); after != "" {
			w.Header().Set("Retry-After", after)
		}
		if status == 401 || status == 402 || status == 403 {
			w.Header().Set("X-Should-Retry", "false")
		}
		writeError(w, status, kind, message)
		return
	}

	result := &translator{model: request.Model}
	if request.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher := http.NewResponseController(w)
		result.emit = func(event string, data object) {
			encoded, _ := json.Marshal(data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded)
			flusher.Flush()
		}
		translate(response.Body, result, func() { result.emit("ping", object{"type": "ping"}) })
	} else {
		whole := &collector{}
		result.emit = whole.emit
		translate(response.Body, result, func() {})
		if whole.failure != nil {
			writeJSON(w, 502, whole.failure)
		} else {
			whole.stopAt(request.Stop)
			writeJSON(w, 200, whole.message)
		}
	}
	usage := result.usage
	p.log.Printf("%s fast=%t input=%d cached=%d output=%d", shape, result.fast, usage.InputTokens, usage.Details.Cached, usage.OutputTokens)
	if usage.InputTokens > 0 {
		p.record(usageEntry{
			Model: request.Model, Plan: credential.plan, Fast: result.fast,
			Input: usage.InputTokens, Cached: usage.Details.Cached, Written: usage.Details.CacheWrite, Output: usage.OutputTokens,
		})
	}
}

func (p *proxy) send(ctx context.Context, bearer string, converted object) (response *http.Response, size int, err error) {
	body, err := json.Marshal(converted)
	if err != nil {
		return nil, 0, err
	}
	request, err := http.NewRequestWithContext(ctx, "POST", p.openAI, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("Content-Type", "application/json")
	response, err = p.client.Do(request)
	return response, len(body), err
}

// refusesFast tells whether fast mode is why OpenAI said no. The answer stays readable.
func refusesFast(response *http.Response) bool {
	if response.StatusCode != http.StatusBadRequest {
		return false
	}
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(data))
	return bytes.Contains(data, []byte("service_tier")) || bytes.Contains(data, []byte("subscription_sharing_unsupported_capability"))
}

// essentialEvents must be readable. Others can change shape without harm.
var essentialEvents = []string{
	"response.output_text.delta", "response.output_item.done", "response.completed", "response.incomplete", "response.failed",
}

// translate reads the OpenAI stream, pinging while the model thinks silently.
func translate(stream io.Reader, result *translator, ping func()) {
	events := make(chan openAIEvent)
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		defer close(events)
		reader := bufio.NewReader(stream)
		for {
			line, err := reader.ReadBytes('\n')
			if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				var event openAIEvent
				if err := json.Unmarshal(data, &event); err != nil && slices.Contains(essentialEvents, event.Type) {
					event = openAIEvent{Type: "error", Message: "OpenAI sent an answer that could not be read"}
				} else if err != nil {
					continue
				}
				if event.Type != "" {
					select {
					case events <- event:
					case <-stopped:
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	idle := time.NewTimer(idleLimit)
	defer idle.Stop()
	for !result.done {
		select {
		case event, ok := <-events:
			if !ok {
				result.fail(openAIError{Message: "the OpenAI stream ended early"})
				return
			}
			idle.Reset(idleLimit)
			result.handle(event)
		case <-ticker.C:
			ping()
		case <-idle.C:
			result.fail(openAIError{Message: "OpenAI went silent and the request was stopped"})
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, body object) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// usedUp leaves out Anthropic's error type on purpose. With it, Claude Code takes the
// error for Anthropic's own and does not try the backup model.
func usedUp(message string) object {
	return object{"error": object{"message": message}}
}

func writeError(w http.ResponseWriter, status int, kind, message string) {
	if status == http.StatusPaymentRequired {
		writeJSON(w, status, usedUp(message))
		return
	}
	writeJSON(w, status, errorBody(kind, message))
}
