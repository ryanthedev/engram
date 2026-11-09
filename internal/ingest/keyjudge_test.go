package ingest_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"context"

	"github.com/ryanthedev/engram/internal/ingest"
	"github.com/ryanthedev/engram/internal/memory"
)

// TestHTTPKeyJudge pins the wire contract: the schema rides in
// response_format, options are numbered from 1 with 0 for none, and an
// unreadable answer is an error (Rekeyer keeps the key on error).
func TestHTTPKeyJudge(t *testing.T) {
	var lastBody map[string]any
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, answer)
	}))
	defer srv.Close()
	j := ingest.NewHTTPKeyJudge(srv.Client(), srv.URL, "m")
	f := fact("bun", "install_path", "/opt/homebrew/bin/bun", t1)
	opts := []memory.SemanticFact{fact("bun", "located_at", "/root/.bun/bin/bun", t0), fact("bun", "version", "1.1", t0)}

	for _, tc := range []struct {
		answer  string
		want    int
		wantErr bool
	}{
		{`{"match":1,"reason":"both say where bun is"}`, 0, false},
		{`{"match":0,"reason":"none"}`, -1, false},
		{`{"match":9,"reason":"?"}`, -1, false},
		{"```json\n{\"match\":2,\"reason\":\"x\"}\n```", 1, false},
		{`not json`, -1, true},
		{`{"reason":"forgot the match"}`, -1, true},
	} {
		answer = tc.answer
		got, err := j.SameAttribute(context.Background(), f, opts)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("answer %q: got %d, err %v; want %d, err %v", tc.answer, got, err, tc.want, tc.wantErr)
		}
	}
	rf, _ := lastBody["response_format"].(map[string]any)
	js, _ := rf["json_schema"].(map[string]any)
	if rf["type"] != "json_schema" || js["schema"] == nil {
		t.Fatalf("response_format = %v, want a json_schema", lastBody["response_format"])
	}
	msgs, _ := lastBody["messages"].([]any)
	user, _ := msgs[1].(map[string]any)["content"].(string)
	if !strings.Contains(user, "1. <fact>bun · located_at") || !strings.Contains(user, "2. <fact>bun · version") {
		t.Fatalf("options not numbered from 1:\n%s", user)
	}
}
