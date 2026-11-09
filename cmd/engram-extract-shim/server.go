// Command engram-extract-shim is a host-side HTTP server that satisfies
// engramd's OpenAI-compatible extraction contract (POST /chat/completions,
// GET /health — see internal/ingest/http.go) by delegating each request to a
// selectable headless agent CLI (agy/codex/claude) running a cheap model at
// low reasoning effort. It exists so engramd's -extract-url can point at
// real extraction instead of cmd/engram-stub-llm's fixture stub, with zero
// changes to engramd's Go extractor. See
// .code-foundations/research/2026-07-08-extraction-cli-shim.md for the full
// reverse-engineered wire contract this mirrors.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// maxRequestBytes bounds the incoming request body — engramd batches events
// into one extraction call, but an unbounded body is still external input
// that must not be trusted to self-limit.
const maxRequestBytes = 4 << 20 // 4 MiB

// Wire types mirror cmd/engram-stub-llm/main.go's chatRequest/chatResponse
// exactly, so engramd's HTTPExtractor (internal/ingest/http.go) cannot tell
// the shim apart from the stub or a real hosted API.
type chatRequest struct {
	Messages []chatMessage `json:"messages"`
	// ResponseFormat, when it carries a JSON schema, asks for that shape
	// instead of facts (OpenAI's response_format; engramd's key judge).
	ResponseFormat *struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []choice `json:"choices"`
	Usage   usage    `json:"usage"`
}

type choice struct {
	Message chatMessage `json:"message"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// Shim serves the extraction contract over HTTP, delegating fact extraction
// to Backend. Timeout bounds each backend invocation so a hung or slow CLI
// becomes a clean, retryable HTTP failure instead of a hang.
type Shim struct {
	Backend Backend
	Timeout time.Duration
	Logger  *slog.Logger
}

// Handler returns the shim's HTTP routes.
func (s *Shim) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/chat/completions", s.handleChatCompletions)
	return mux
}

func (s *Shim) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Shim) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// handleChatCompletions implements the extraction contract: decode the
// request (external input — validated before use), find the last system and
// user messages (mirrors HTTPExtractor's system+user pair), invoke the
// selected backend under a bounded timeout, degrade its output through
// parseFacts, and wrap the result in the stub-shaped envelope. Backend
// failure (non-zero exit or timeout) returns 502 — a clean, retryable HTTP
// error engramd's outbox can retry, never a hang and never a 500 that would
// dead-letter the event.
func (s *Shim) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.logger().Warn("engram-extract-shim: bad request body", "err", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	var systemPrompt, userPrompt string
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			systemPrompt = m.Content
		case "user":
			userPrompt = m.Content
		}
	}
	if userPrompt == "" {
		s.logger().Warn("engram-extract-shim: request carried no user message")
		http.Error(w, "request must include a user message", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.Timeout)
	defer cancel()

	if rf := req.ResponseFormat; rf != nil && len(rf.JSONSchema.Schema) > 0 && string(rf.JSONSchema.Schema) != "null" {
		s.handleSchema(ctx, w, systemPrompt, userPrompt, string(rf.JSONSchema.Schema))
		return
	}

	start := time.Now()
	stdout, err := s.Backend.Run(ctx, systemPrompt, userPrompt)
	var facts []fact
	if err == nil {
		facts, err = parseFacts(stdout)
	}
	if err != nil {
		// Any backend failure (non-zero exit, timeout, unparseable output,
		// or an unrecognized error from a future backend) is treated as one
		// uniform, retryable upstream failure — never a 500 that would look
		// like a shim bug, and never "[]", which would complete the event
		// with its facts lost.
		s.logger().Error("engram-extract-shim: extraction failed", "err", err, "duration", time.Since(start).Round(time.Millisecond))
		http.Error(w, "extraction backend unavailable", http.StatusBadGateway)
		return
	}
	s.logger().Info("engram-extract-shim: extracted", "facts", len(facts), "duration", time.Since(start).Round(time.Millisecond), "prompt_bytes", len(userPrompt))

	// usage is an estimate: the CLIs don't report tokens in one comparable
	// form, so engramd's cost meter sees a rough size, not a bill.
	resp := chatResponse{
		Choices: []choice{{Message: chatMessage{Role: "assistant", Content: marshalFacts(facts)}}},
		Usage:   usage{PromptTokens: len(userPrompt) / 4, CompletionTokens: 24*len(facts) + 8},
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.logger().Error("engram-extract-shim: encoding response", "err", err)
	}
}

// handleSchema answers a request that brought its own JSON schema: the
// backend enforces that schema and its JSON object is the message content,
// not parsed as facts. A backend that can't enforce a schema is a 400, and
// output that isn't a JSON object a 502: never a silently wrong shape.
func (s *Shim) handleSchema(ctx context.Context, w http.ResponseWriter, systemPrompt, userPrompt, schema string) {
	sb, ok := s.Backend.(SchemaBackend)
	if !ok {
		http.Error(w, "this backend can't enforce response_format", http.StatusBadRequest)
		return
	}
	start := time.Now()
	out, err := sb.RunSchema(ctx, systemPrompt, userPrompt, schema)
	content := strings.TrimSpace(stripCodeFences(out))
	var obj map[string]json.RawMessage
	if err == nil {
		if jerr := json.Unmarshal([]byte(content), &obj); jerr != nil {
			err = fmt.Errorf("%w: output isn't a JSON object", ErrUnparseable)
		}
	}
	if err != nil {
		s.logger().Error("engram-extract-shim: schema call failed", "err", err, "duration", time.Since(start).Round(time.Millisecond))
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	s.logger().Info("engram-extract-shim: schema call", "duration", time.Since(start).Round(time.Millisecond), "prompt_bytes", len(userPrompt))
	resp := chatResponse{
		Choices: []choice{{Message: chatMessage{Role: "assistant", Content: content}}},
		Usage:   usage{PromptTokens: len(userPrompt) / 4, CompletionTokens: len(content) / 4},
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.logger().Error("engram-extract-shim: encoding response", "err", err)
	}
}
