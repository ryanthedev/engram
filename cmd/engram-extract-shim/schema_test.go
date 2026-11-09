package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// schemaFake records the schema each call asked for.
type schemaFake struct {
	out    string
	schema string
	calls  int
}

func (f *schemaFake) Run(ctx context.Context, sys, user string) (string, error) {
	return f.RunSchema(ctx, sys, user, factsSchema)
}

func (f *schemaFake) RunSchema(_ context.Context, _, _ string, schema string) (string, error) {
	f.calls++
	f.schema = schema
	return f.out, nil
}

func post(t *testing.T, s *Shim, body string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/chat/completions", bytes.NewBufferString(body)))
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Choices) == 0 {
		return rec.Code, rec.Body.String()
	}
	return rec.Code, resp.Choices[0].Message.Content
}

const judgeReq = `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}],` +
	`"response_format":{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"match":{"type":"integer"}}}}}}`

// TestShimHonorsResponseFormat: a request carrying response_format's JSON
// schema runs the backend with that schema and returns its JSON object as
// the message, unparsed as facts; a plain request still uses factsSchema.
func TestShimHonorsResponseFormat(t *testing.T) {
	fake := &schemaFake{out: `{"match":1,"reason":"same"}`}
	code, content := post(t, newTestShim(fake), judgeReq)
	if code != http.StatusOK || content != `{"match":1,"reason":"same"}` {
		t.Fatalf("code %d content %q", code, content)
	}
	if !strings.Contains(fake.schema, `"match"`) {
		t.Fatalf("backend ran with schema %q, want the request's", fake.schema)
	}

	fake.out = `{"facts":[{"subject":"a","predicate":"b","object":"c","statement":"s","valid_at":null,"cardinality":"one"}]}`
	code, content = post(t, newTestShim(fake), `{"messages":[{"role":"user","content":"u"}]}`)
	if code != http.StatusOK || fake.schema != factsSchema || !strings.Contains(content, `"subject":"a"`) {
		t.Fatalf("default path: code %d, schema facts=%v, content %q", code, fake.schema == factsSchema, content)
	}
}

// TestShimRejectsUnhonorableSchema: a backend that can't take a schema, or
// output that isn't a JSON object, is an error, never a silently wrong shape.
func TestShimRejectsUnhonorableSchema(t *testing.T) {
	plain := fakeBackend{run: func(context.Context, string, string) (string, error) { return `{"facts":[]}`, nil }}
	if code, _ := post(t, newTestShim(plain), judgeReq); code != http.StatusBadRequest {
		t.Fatalf("plain backend with response_format: code %d, want 400", code)
	}
	if code, _ := post(t, newTestShim(&schemaFake{out: "sure, match 1"}), judgeReq); code != http.StatusBadGateway {
		t.Fatalf("non-JSON output: code %d, want 502", code)
	}
}

// TestBackendArgsCarryTheSchema: every CLI backend passes the schema it was
// given, and the ensemble routes a custom schema to its judge model alone.
func TestBackendArgsCarryTheSchema(t *testing.T) {
	const custom = `{"type":"object"}`
	for name, args := range map[string][]string{
		"agy":    agyBackend{}.args("s", "u", custom),
		"claude": claudeBackend{}.args("s", "u", custom),
	} {
		if !containsPair(args, "--json-schema", custom) {
			t.Errorf("%s args %v lack --json-schema %s", name, args, custom)
		}
	}
	judge := &schemaFake{out: `{"match":0,"reason":"no"}`}
	e := ensembleBackend{Agy: &schemaFake{}, Codex: &schemaFake{}, Judge: judge}
	out, err := e.RunSchema(context.Background(), "s", "u", custom)
	if err != nil || out != judge.out || judge.schema != custom {
		t.Fatalf("ensemble RunSchema = %q, %v; judge schema %q", out, err, judge.schema)
	}
	if e.Agy.(*schemaFake).calls+e.Codex.(*schemaFake).calls != 0 {
		t.Fatal("a custom schema must not fan out to the extraction legs")
	}
}

func containsPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}
