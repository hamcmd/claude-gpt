package main

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

const pingInterval = 15 * time.Second

// Our pings hide a dead connection from Claude Code, so silence is limited here.
var idleLimit = 5 * time.Minute

type proxy struct {
	key      string
	token    string
	upstream string
	client   *http.Client
	log      *log.Logger
}

// newProxy logs request shapes, never content, to the file named in CLAUDE_GPT_LOG.
func newProxy(key, token, upstream string) http.Handler {
	output := io.Discard
	if path := os.Getenv("CLAUDE_GPT_LOG"); path != "" {
		if file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil && file.Chmod(0o600) == nil {
			output = file
		}
	}
	// The pings notice a connection that died while the Mac slept.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = idleLimit
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: pingInterval, PingTimeout: pingInterval}
	p := &proxy{key: key, token: token, upstream: upstream, client: &http.Client{Transport: transport, CheckRedirect: stopRedirect}, log: log.New(output, "", log.LstdFlags)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", p.messages)
	return mux
}

// stopRedirect makes sure a conversation only ever goes to OpenAI's own address.
func stopRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (p *proxy) messages(w http.ResponseWriter, r *http.Request) {
	given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(given), []byte(p.token)) != 1 {
		writeError(w, 401, "authentication_error", "wrong local token")
		return
	}
	var request messagesRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, 400, "invalid_request_error", err.Error())
		return
	}

	if request.Thread.Type == "continue" {
		// Only the newest messages were sent. This wording makes Claude Code resend all.
		writeError(w, 400, "invalid_request_error", "capability_rejected: beta_header:message-threads-2026-08-12")
		return
	}
	request.Model = resolveModel(request.Model)

	converted := convertRequest(request, r.Header.Get("X-Claude-Code-Session-Id"))
	body, err := json.Marshal(converted)
	if err != nil {
		writeError(w, 400, "invalid_request_error", err.Error())
		return
	}
	upstream, err := http.NewRequestWithContext(r.Context(), "POST", p.upstream, bytes.NewReader(body))
	if err != nil {
		writeError(w, 500, "api_error", err.Error())
		return
	}
	upstream.Header.Set("Authorization", "Bearer "+p.key)
	upstream.Header.Set("Content-Type", "application/json")
	response, err := p.client.Do(upstream)
	if err != nil {
		writeError(w, 502, "api_error", "could not reach OpenAI: "+err.Error())
		return
	}
	defer response.Body.Close()

	w.Header().Set("Request-Id", response.Header.Get("X-Request-Id"))
	tools, _ := converted["tools"].([]object)
	reasoning := converted["reasoning"].(object)
	shape := fmt.Sprintf("model=%q effort=%q tools=%d/%d messages=%d bytes=%d",
		request.Model, reasoning["effort"], len(tools), len(request.Tools), len(request.Messages), len(body))
	if response.StatusCode != http.StatusOK {
		var wrapper struct {
			Error openAIError `json:"error"`
		}
		data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		json.Unmarshal(data, &wrapper)
		status, kind, message := describeError(response.StatusCode, wrapper.Error)
		if status < 400 {
			status = http.StatusBadGateway
		}
		p.log.Printf("%s status=%d code=%q", shape, response.StatusCode, wrapper.Error.Code)
		if after := response.Header.Get("Retry-After"); after != "" {
			w.Header().Set("Retry-After", after)
		}
		if wrapper.Error.Code == "insufficient_quota" || status == 401 || status == 403 {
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
	p.log.Printf("%s input=%d cached=%d output=%d", shape, result.usage.InputTokens, result.usage.Details.Cached, result.usage.OutputTokens)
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

func writeError(w http.ResponseWriter, status int, kind, message string) {
	writeJSON(w, status, errorBody(kind, message))
}
