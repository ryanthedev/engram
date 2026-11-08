package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeCluster simulates the small OpenSearch surface Apply touches: the root
// version endpoint, template/pipeline PUTs, and index HEAD/PUT.
type fakeCluster struct {
	mu        sync.Mutex
	version   string
	templates map[string][]byte
	pipelines map[string][]byte
	indices   map[string]bool
	// mappings holds each index's top-level properties: copied from the
	// matching template at create time, extended by PUT _mapping.
	mappings map[string]map[string]json.RawMessage
	puts     []string
}

func newFakeCluster(version string) *fakeCluster {
	return &fakeCluster{
		version:   version,
		templates: map[string][]byte{},
		pipelines: map[string][]byte{},
		indices:   map[string]bool{},
		mappings:  map[string]map[string]json.RawMessage{},
	}
}

// templateProperties returns the top-level properties of a template body.
func templateProperties(body []byte) map[string]json.RawMessage {
	var t struct {
		Template struct {
			Mappings struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"mappings"`
		} `json:"template"`
	}
	_ = json.Unmarshal(body, &t)
	out := map[string]json.RawMessage{}
	for k, v := range t.Template.Mappings.Properties {
		out[k] = v
	}
	return out
}

// createIndexLocked makes index with the properties of the template whose
// name prefixes it, as OpenSearch's index_patterns would. f.mu must be held.
func (f *fakeCluster) createIndexLocked(index string) {
	f.indices[index] = true
	f.mappings[index] = map[string]json.RawMessage{}
	for name, body := range f.templates {
		if strings.HasPrefix(index, name) {
			f.mappings[index] = templateProperties(body)
		}
	}
}

func (f *fakeCluster) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/")
		switch {
		case r.URL.Path == "/" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `{"version":{"number":%q}}`, f.version)
		case strings.HasPrefix(path, "_index_template/") && r.Method == http.MethodPut:
			name := strings.TrimPrefix(path, "_index_template/")
			body, _ := io.ReadAll(r.Body)
			f.templates[name] = body
			f.puts = append(f.puts, "template:"+name)
			fmt.Fprint(w, `{"acknowledged":true}`)
		case strings.HasPrefix(path, "_search/pipeline/") && r.Method == http.MethodPut:
			name := strings.TrimPrefix(path, "_search/pipeline/")
			f.pipelines[name] = nil
			f.puts = append(f.puts, "pipeline:"+name)
			fmt.Fprint(w, `{"acknowledged":true}`)
		case strings.HasSuffix(path, "/_mapping") && r.Method == http.MethodGet:
			index := strings.TrimSuffix(path, "/_mapping")
			props, ok := f.mappings[index]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{index: map[string]any{"mappings": map[string]any{"properties": props}}})
		case strings.HasSuffix(path, "/_mapping") && r.Method == http.MethodPut:
			index := strings.TrimSuffix(path, "/_mapping")
			var req struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || f.mappings[index] == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for k, v := range req.Properties {
				if _, exists := f.mappings[index][k]; exists {
					w.WriteHeader(http.StatusBadRequest) // the sync must never resend an existing field
					return
				}
				f.mappings[index][k] = v
			}
			f.puts = append(f.puts, "mapping:"+index)
			fmt.Fprint(w, `{"acknowledged":true}`)
		case r.Method == http.MethodHead:
			if f.indices[path] {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPut:
			if f.indices[path] {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"type":"resource_already_exists_exception"}}`)
				return
			}
			f.createIndexLocked(path)
			f.puts = append(f.puts, "index:"+path)
			fmt.Fprint(w, `{"acknowledged":true}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
}

// TestDW_0_4_ApplyIsIdempotentAgainstFakeCluster verifies the apply tool's
// contract on a simulated 3.1 cluster: first run creates the indices, the
// re-run changes nothing (Changed() == false) and never re-PUTs an index.
func TestDW_0_4_ApplyIsIdempotentAgainstFakeCluster(t *testing.T) {
	fake := newFakeCluster("3.1.0")
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	res1, err := Apply(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if !res1.Changed() {
		t.Error("first apply should create indices (Changed() == true)")
	}
	for _, name := range []string{EpisodicIndex, SemanticIndex} {
		if res1.Actions[name] != "created" {
			t.Errorf("first apply: %s action = %q, want created", name, res1.Actions[name])
		}
	}
	if _, ok := fake.templates[EpisodicTemplateName]; !ok {
		t.Error("episodic template not applied")
	}
	if _, ok := fake.templates[SemanticTemplateName]; !ok {
		t.Error("semantic template not applied")
	}
	if _, ok := fake.pipelines[RRFPipelineName]; !ok {
		t.Error("RRF pipeline not applied")
	}

	putsAfterFirst := len(fake.puts)
	res2, err := Apply(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("second apply must be a no-op, got error: %v", err)
	}
	if res2.Changed() {
		t.Error("second apply should be a no-op (Changed() == false)")
	}
	for _, name := range []string{EpisodicIndex, SemanticIndex} {
		if res2.Actions[name] != "unchanged" {
			t.Errorf("second apply: %s action = %q, want unchanged", name, res2.Actions[name])
		}
	}
	// Idempotent definition upserts are allowed; index re-creates are not.
	for _, p := range fake.puts[putsAfterFirst:] {
		if strings.HasPrefix(p, "index:") {
			t.Errorf("second apply re-created %s", p)
		}
	}
}

// TestApplyRejectsWrongClusterVersion covers the D14 edge case: any cluster
// off the pinned 3.1 line is refused with a clear message — one code path,
// no fallback.
func TestApplyRejectsWrongClusterVersion(t *testing.T) {
	for _, version := range []string{"2.19.1", "3.0.0", "3.2.0"} {
		t.Run(version, func(t *testing.T) {
			fake := newFakeCluster(version)
			srv := httptest.NewServer(fake.handler())
			defer srv.Close()

			_, err := Apply(context.Background(), srv.Client(), srv.URL)
			if err == nil {
				t.Fatalf("apply accepted cluster version %s; pinned to %sx", version, PinnedVersionPrefix)
			}
			msg := err.Error()
			if !strings.Contains(msg, version) || !strings.Contains(msg, "3.1.") {
				t.Errorf("version error should name both versions, got: %v", err)
			}
			if len(fake.puts) != 0 {
				t.Errorf("apply touched a wrong-version cluster: %v", fake.puts)
			}
		})
	}
}

// TestApplyToleratesConcurrentCreateRace pins the fix for a race the live
// spikes exposed: HEAD-then-PUT is not atomic, so a concurrent Apply can
// create the index between the exists check and the create. The losing PUT's
// resource_already_exists_exception must read as "unchanged", not an error.
func TestApplyToleratesConcurrentCreateRace(t *testing.T) {
	fake := newFakeCluster("3.1.0")
	// Pre-create the indices (as the winner would, from current templates)
	// but keep HEAD answering 404, simulating the winner landing after our
	// exists check.
	for _, tmpl := range []struct {
		name string
		body []byte
	}{{EpisodicTemplateName, EpisodicTemplateJSON}, {SemanticTemplateName, SemanticTemplateJSON}, {LedgerTemplateName, LedgerTemplateJSON},
		{AuthTokenTemplateName, AuthTokenTemplateJSON}, {ACLEdgesTemplateName, ACLEdgesTemplateJSON}, {KnowledgeCollectionsTemplateName, KnowledgeCollectionsTemplateJSON}} {
		fake.templates[tmpl.name] = tmpl.body
	}
	for _, idx := range []string{EpisodicIndex, SemanticIndex, LedgerIndex, AuthTokenIndex, ACLEdgesIndex, KnowledgeCollectionsIndex} {
		fake.createIndexLocked(idx)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPut && !strings.Contains(r.URL.Path, "_index_template") && !strings.Contains(r.URL.Path, "_search/pipeline") {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"type":"resource_already_exists_exception"}}`)
			return
		}
		fake.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	res, err := Apply(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("apply must tolerate the concurrent-create race, got: %v", err)
	}
	for _, idx := range []string{EpisodicIndex, SemanticIndex} {
		if res.Actions[idx] != "unchanged" {
			t.Errorf("raced index %s action = %q, want unchanged", idx, res.Actions[idx])
		}
	}
}

// TestApplyReportsUnreachableCluster verifies a connection failure surfaces
// as a clear error rather than a partial apply.
func TestApplyReportsUnreachableCluster(t *testing.T) {
	_, err := Apply(context.Background(), http.DefaultClient, "http://127.0.0.1:1")
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("want unreachable-cluster error, got: %v", err)
	}
}

// TestTemplateJSONRoundTrips guards the embedded artifacts against syntax
// rot: every embedded byte blob must be valid JSON.
func TestTemplateJSONRoundTrips(t *testing.T) {
	for name, blob := range map[string][]byte{
		"episodic":     EpisodicTemplateJSON,
		"semantic":     SemanticTemplateJSON,
		"rrf-pipeline": RRFPipelineJSON,
	} {
		var v any
		if err := json.Unmarshal(blob, &v); err != nil {
			t.Errorf("%s template is not valid JSON: %v", name, err)
		}
	}
}

// TestApplyAddsNewTemplateFieldsToExistingIndex pins the additive mapping
// sync: an index created before a template gained a field (here the
// semantic index before "cardinality", 2026-11-08) gets exactly that field,
// existing fields are never resent, and a second run is a no-op. Tier
// indices are "dynamic": "strict", so without this every write carrying the
// new field would be rejected.
func TestApplyAddsNewTemplateFieldsToExistingIndex(t *testing.T) {
	fake := newFakeCluster("3.1.0")
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	if _, err := Apply(context.Background(), srv.Client(), srv.URL); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	// Simulate an index created by an older template: drop the field.
	fake.mu.Lock()
	delete(fake.mappings[SemanticIndex], "cardinality")
	fake.puts = nil
	fake.mu.Unlock()

	res, err := Apply(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("apply over an old index: %v", err)
	}
	if res.Actions[SemanticIndex] != "mapped" || !res.Changed() {
		t.Fatalf("semantic action = %q (changed %v), want mapped", res.Actions[SemanticIndex], res.Changed())
	}
	if res.Actions[EpisodicIndex] != "unchanged" {
		t.Errorf("episodic action = %q, want unchanged", res.Actions[EpisodicIndex])
	}
	if _, ok := fake.mappings[SemanticIndex]["cardinality"]; !ok {
		t.Fatal("cardinality was not added to the existing semantic index")
	}
	if got := strings.Join(fake.puts, ","); strings.Count(got, "mapping:") != 1 {
		t.Errorf("mapping PUTs = %q, want exactly one (the semantic index)", got)
	}

	res, err = Apply(context.Background(), srv.Client(), srv.URL)
	if err != nil || res.Changed() {
		t.Fatalf("third apply must be a no-op: changed=%v err=%v", res.Changed(), err)
	}
}
