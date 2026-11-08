package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ApplyResult reports what one Apply run did per resource: "created" for new
// resources, "applied" for idempotent re-PUTs of definitions (templates and
// pipeline PUTs are upserts), "mapped" for an existing index that gained
// fields its template added since it was created, and "unchanged" for an
// index already up to date.
type ApplyResult struct {
	// Actions maps resource name → action taken.
	Actions map[string]string
	// Version is the cluster's reported version.number.
	Version string
}

// Changed reports whether the run created anything (false means the run was
// a pure no-op re-application — the DW-0.4 idempotency contract).
func (r ApplyResult) Changed() bool {
	for _, a := range r.Actions {
		if a == "created" || a == "mapped" {
			return true
		}
	}
	return false
}

// Apply idempotently applies Engram's cluster contract to the OpenSearch at
// baseURL: the episodic + semantic + extraction-ledger index templates, their
// concrete indices, and the RRF search pipeline. It refuses to touch any cluster whose version
// is not the pinned 3.1 line (D14) — one code path, no fallback. Re-running
// against an up-to-date cluster is a no-op (Changed() == false).
func Apply(ctx context.Context, client *http.Client, baseURL string) (ApplyResult, error) {
	if client == nil {
		client = http.DefaultClient
	}
	base := strings.TrimRight(baseURL, "/")
	res := ApplyResult{Actions: map[string]string{}}

	version, err := clusterVersion(ctx, client, base)
	if err != nil {
		return res, err
	}
	res.Version = version
	if !strings.HasPrefix(version, PinnedVersionPrefix) {
		return res, fmt.Errorf("store: cluster at %s runs OpenSearch %s but Engram is pinned to %sx exactly (D14); refusing to apply — point ENGRAM_OPENSEARCH_URL at a %sx cluster", base, version, PinnedVersionPrefix, PinnedVersionPrefix)
	}

	steps := []struct {
		name   string
		method string
		path   string
		body   []byte
		upsert bool // PUT is an idempotent upsert; report "applied"
	}{
		{EpisodicTemplateName, http.MethodPut, "/_index_template/" + EpisodicTemplateName, EpisodicTemplateJSON, true},
		{SemanticTemplateName, http.MethodPut, "/_index_template/" + SemanticTemplateName, SemanticTemplateJSON, true},
		{LedgerTemplateName, http.MethodPut, "/_index_template/" + LedgerTemplateName, LedgerTemplateJSON, true},
		{AuthTokenTemplateName, http.MethodPut, "/_index_template/" + AuthTokenTemplateName, AuthTokenTemplateJSON, true},
		{ACLEdgesTemplateName, http.MethodPut, "/_index_template/" + ACLEdgesTemplateName, ACLEdgesTemplateJSON, true},
		{KnowledgeCollectionsTemplateName, http.MethodPut, "/_index_template/" + KnowledgeCollectionsTemplateName, KnowledgeCollectionsTemplateJSON, true},
		{RRFPipelineName, http.MethodPut, "/_search/pipeline/" + RRFPipelineName, RRFPipelineJSON, true},
	}
	for _, s := range steps {
		if err := do(ctx, client, s.method, base+s.path, s.body); err != nil {
			return res, fmt.Errorf("store: applying %s: %w", s.name, err)
		}
		res.Actions[s.name] = "applied"
	}

	for _, idx := range []struct {
		name     string
		template []byte
	}{
		{EpisodicIndex, EpisodicTemplateJSON},
		{SemanticIndex, SemanticTemplateJSON},
		{LedgerIndex, LedgerTemplateJSON},
		{AuthTokenIndex, AuthTokenTemplateJSON},
		{ACLEdgesIndex, ACLEdgesTemplateJSON},
		{KnowledgeCollectionsIndex, KnowledgeCollectionsTemplateJSON},
	} {
		action, err := ensureMappedIndex(ctx, client, base, idx.name, idx.template)
		if err != nil {
			return res, err
		}
		res.Actions[idx.name] = action
	}
	return res, nil
}

// ensureMappedIndex is ensureIndex for a template-backed index that may
// already exist: a new index inherits the template whole, and an existing
// one gains any top-level fields the template has added since it was created
// (see syncMapping). It reports "created", "mapped" or "unchanged".
func ensureMappedIndex(ctx context.Context, client *http.Client, base, index string, template []byte) (string, error) {
	action, err := ensureIndex(ctx, client, base, index, nil)
	if err != nil || action != "unchanged" {
		return action, err
	}
	added, err := syncMapping(ctx, client, base, index, template)
	if err != nil {
		return "", err
	}
	if added > 0 {
		return "mapped", nil
	}
	return "unchanged", nil
}

// syncMapping adds to an existing index the top-level fields its index
// template declares but the live mapping lacks, and returns how many it
// added. It is additive only: it never sends a field the index already has,
// so it can't change a field's type or parameters. Tier indices are
// "dynamic": "strict", so without this a field added to a template rejects
// every write to an index created before the change.
func syncMapping(ctx context.Context, client *http.Client, base, index string, template []byte) (int, error) {
	var tmpl struct {
		Template struct {
			Mappings struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"mappings"`
		} `json:"template"`
	}
	if err := json.Unmarshal(template, &tmpl); err != nil {
		return 0, fmt.Errorf("store: parsing template for %s: %w", index, err)
	}
	want := tmpl.Template.Mappings.Properties
	if len(want) == 0 {
		return 0, nil
	}
	have, err := liveProperties(ctx, client, base, index)
	if err != nil {
		return 0, err
	}
	missing := map[string]json.RawMessage{}
	for name, def := range want {
		if _, ok := have[name]; !ok {
			missing[name] = def
		}
	}
	if len(missing) == 0 {
		return 0, nil
	}
	body, err := json.Marshal(map[string]any{"properties": missing})
	if err != nil {
		return 0, err
	}
	if err := do(ctx, client, http.MethodPut, base+"/"+index+"/_mapping", body); err != nil {
		return 0, fmt.Errorf("store: adding fields to %s: %w", index, err)
	}
	return len(missing), nil
}

// liveProperties returns the top-level mapped fields of index (or of the
// index an alias points at).
func liveProperties(ctx context.Context, client *http.Client, base, index string) (map[string]json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+index+"/_mapping", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("store: reading mapping of %s: %w", index, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("store: reading mapping of %s returned %s: %s", index, resp.Status, string(b))
	}
	var byIndex map[string]struct {
		Mappings struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"mappings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&byIndex); err != nil {
		return nil, fmt.Errorf("store: decoding mapping of %s: %w", index, err)
	}
	props := map[string]json.RawMessage{}
	for _, m := range byIndex {
		for k, v := range m.Mappings.Properties {
			props[k] = v
		}
	}
	return props, nil
}

// ensureIndex idempotently creates index if absent, inheriting whatever
// engram-<tier>* template already matches its name (Apply PUTs the templates
// first). A nil body creates a bare index; a non-nil body is the create-time
// definition (mappings/aliases — the collection registry's data indices). It
// returns "unchanged" when the index already exists — including when a
// concurrent creator won the exists-check/create race — and "created" when
// this call made it. It is the shared body behind Apply's default indices,
// EnsureIndices' configured ones, and CollectionRegistry provisioning.
func ensureIndex(ctx context.Context, client *http.Client, base, index string, body []byte) (action string, err error) {
	exists, err := indexExists(ctx, client, base, index)
	if err != nil {
		return "", fmt.Errorf("store: checking index %s: %w", index, err)
	}
	if exists {
		return "unchanged", nil
	}
	switch err := do(ctx, client, http.MethodPut, base+"/"+index, body); {
	case err == nil:
		return "created", nil
	case strings.Contains(err.Error(), "resource_already_exists_exception"):
		// A concurrent creator won the exists-check/create race; the index is
		// there, which is all idempotency promises.
		return "unchanged", nil
	default:
		return "", fmt.Errorf("store: creating index %s: %w", index, err)
	}
}

// EnsureIndices materializes THIS store's configured episodic/semantic/ledger
// index names on the cluster so a fresh instance whose -episodic/-semantic/
// -ledger-index override points at not-yet-created indices reconciles its
// first fact with no manual bootstrap. It is the boot-time suspenders to the
// read-path 404-as-empty belt: call it once at startup, AFTER Apply has PUT
// the index templates, so each created index inherits the engram-<tier>*
// mapping (knn_vector + bi-temporal fields).
//
// Each configured name is first validated against its required engram-<tier>*
// template prefix: an override that would inherit the WRONG template (e.g. a
// semantic index misnamed under the episodic pattern) is rejected here as a
// loud boot error rather than silently created with a wrong dynamic mapping.
// Creation is idempotent — re-running reports every index "unchanged" — and
// returns each configured index name mapped to its action.
func (s *OpenSearchStore) EnsureIndices(ctx context.Context) (map[string]string, error) {
	base := strings.TrimRight(s.baseURL, "/")
	configured := []struct {
		name     string
		prefix   string
		template []byte
	}{
		{s.episodicIndex, EpisodicTemplateName, EpisodicTemplateJSON},
		{s.semanticIndex, SemanticTemplateName, SemanticTemplateJSON},
		{s.ledgerIndex, LedgerTemplateName, LedgerTemplateJSON},
	}
	actions := make(map[string]string, len(configured))
	for _, c := range configured {
		if !strings.HasPrefix(c.name, c.prefix) {
			return actions, fmt.Errorf("store: configured index %q does not match template pattern %q* — it would inherit the wrong mapping; rename it to start with %q", c.name, c.prefix, c.prefix)
		}
		action, err := ensureMappedIndex(ctx, s.client, base, c.name, c.template)
		if err != nil {
			return actions, err
		}
		actions[c.name] = action
	}
	return actions, nil
}

// clusterVersion fetches version.number from the cluster root endpoint.
func clusterVersion(ctx context.Context, client *http.Client, base string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("store: cluster unreachable at %s: %w", base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("store: cluster root returned %s", resp.Status)
	}
	var info struct {
		Version struct {
			Number string `json:"number"`
		} `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", fmt.Errorf("store: decoding cluster info: %w", err)
	}
	if info.Version.Number == "" {
		return "", fmt.Errorf("store: cluster info has no version.number")
	}
	return info.Version.Number, nil
}

func indexExists(ctx context.Context, client *http.Client, base, index string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, base+"/"+index, nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("HEAD %s returned %s", index, resp.Status)
	}
}

func do(ctx context.Context, client *http.Client, method, url string, body []byte) error {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("%s %s returned %s: %s", method, url, resp.Status, string(b))
	}
	return nil
}

// DefaultTimeout is a sane default for apply-tool HTTP calls.
const DefaultTimeout = 30 * time.Second
