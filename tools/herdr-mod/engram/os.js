// Data layer: reads engram's OpenSearch directly (no gRPC, no token).
//
// This bypasses engram's ACL: it sees every tenant's records. It is a local
// dev tool for one person's store, not a client to ship to a team.

export const IDX = {
  episodic: "engram-episodic-000001",
  semantic: "engram-semantic-000001",
  ledger: "engram-ledger-000001",
  entities: "engram-graph-entities-000001",
  edges: "engram-graph-edges-000001",
};

// Never pull vectors back: entities alone are 66 MB with them.
const NO_VEC = { excludes: ["*_embedding", "embedding", "extraction"] };

// A fact is current when nothing invalidated or expired it.
export const CURRENT = { bool: { must_not: [{ exists: { field: "invalid_at" } }, { exists: { field: "expired_at" } }] } };

export class Store {
  constructor(url, embedUrl) { this.url = url.replace(/\/$/, ""); this.embedUrl = embedUrl; }

  async req(path, body) {
    const r = await fetch(`${this.url}/${path}`, body === undefined ? {} : {
      method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify(body),
    });
    const text = await r.text();
    if (!r.ok) throw new Error(`OpenSearch ${r.status}: ${text.slice(0, 160)}`);
    return JSON.parse(text);
  }

  async search(index, body) {
    const r = await this.req(`${index}/_search`, { _source: NO_VEC, ...body });
    return r;
  }

  async hits(index, body) {
    return (await this.search(index, body)).hits.hits.map((h) => ({ id: h._id, ...h._source }));
  }

  async count(index, query) {
    return (await this.req(`${index}/_count`, query ? { query } : {})).count;
  }

  // ---- Feed -------------------------------------------------------------

  async recentEvents(size = 60) {
    const events = await this.hits(IDX.episodic, { size, sort: [{ occurred_at: "desc" }] });
    if (!events.length) return events;
    // How many facts each event produced: semantic.source_ids holds the event_id.
    const ids = events.map((e) => e.event_id);
    const r = await this.search(IDX.semantic, {
      size: 0, query: { terms: { source_ids: ids } },
      aggs: { by: { terms: { field: "source_ids", size: ids.length * 4, include: ids } } },
    });
    const n = new Map(r.aggregations.by.buckets.map((b) => [b.key, b.doc_count]));
    for (const e of events) e.factCount = n.get(e.event_id) ?? 0;
    return events;
  }

  factsFrom(eventId) {
    return this.hits(IDX.semantic, { size: 50, query: { term: { source_ids: eventId } }, sort: [{ created_at: "asc" }] });
  }

  // ---- Search -----------------------------------------------------------

  async embed(text) {
    const r = await fetch(`${this.embedUrl}/embed`, {
      method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ inputs: [text] }),
    });
    if (!r.ok) throw new Error(`embedder ${r.status}`);
    return (await r.json())[0];
  }

  // BM25 + kNN per tier, fused with reciprocal rank fusion (k = 60), the same
  // shape as engram's server-side retrieval but computed here. Ranking is close
  // to `engram search`, not identical (no ACL, no server boosts).
  async hybrid(query, { superseded = false, k = 25 } = {}) {
    let vec = null, vecErr = null;
    try { vec = await this.embed(query); } catch (e) { vecErr = String(e.message ?? e); }
    const semFilter = superseded ? [] : [CURRENT];
    const tiers = [
      { tier: "episodic", index: IDX.episodic, text: ["text"], vecField: "text_embedding", filter: [] },
      { tier: "semantic", index: IDX.semantic, text: ["statement^2", "subject", "object", "predicate"], vecField: "fact_embedding", filter: semFilter },
    ];
    // Lists in a fixed order, so ties break the same way on every run.
    const lists = (await Promise.all(tiers.map(async (t) => {
      const bm = this.hits(t.index, { size: k, query: { bool: { must: [{ multi_match: { query, fields: t.text } }], filter: t.filter } } });
      const kn = vec ? this.hits(t.index, { size: k, query: { knn: { [t.vecField]: { vector: vec, k, ...(t.filter.length ? { filter: { bool: { filter: t.filter } } } : {}) } } } }) : Promise.resolve([]);
      const [a, b] = await Promise.all([bm, kn]);
      return [a.map((h) => ({ ...h, tier: t.tier })), b.map((h) => ({ ...h, tier: t.tier }))];
    }))).flat();
    const fused = new Map();
    for (const list of lists) list.forEach((h, rank) => {
      const key = `${h.tier}:${h.id}`;
      const cur = fused.get(key) ?? { ...h, score: 0 };
      cur.score += 1 / (60 + rank + 1);
      fused.set(key, cur);
    });
    return { hits: [...fused.values()].sort((a, b) => b.score - a.score || (a.id < b.id ? -1 : 1)).slice(0, k), keywordOnly: !vec, vecErr };
  }

  // A fact's version chain: what it replaced (supersedes) and what replaced it.
  async history(fact) {
    const older = [];
    let at = fact.supersedes;
    for (let i = 0; at && i < 10; i++) {
      const [f] = await this.hits(IDX.semantic, { size: 1, query: { ids: { values: [at] } } });
      if (!f) break;
      older.push(f); at = f.supersedes;
    }
    const newer = await this.hits(IDX.semantic, { size: 10, query: { term: { supersedes: fact.id } } });
    // Facts on the same subject+predicate that did NOT supersede each other:
    // the duplicates the reconciler failed to merge.
    const siblings = fact.subject && fact.predicate ? (await this.hits(IDX.semantic, {
      size: 10, query: { bool: { filter: [{ term: { "subject": fact.subject } }, { term: { predicate: fact.predicate } }], must_not: [{ ids: { values: [fact.id] } }] } },
    }).catch(() => [])) : [];
    return { older, newer, siblings };
  }

  async eventById(eventId) {
    const [e] = await this.hits(IDX.episodic, { size: 1, query: { term: { event_id: eventId } } });
    return e ?? null;
  }

  // ---- Graph ------------------------------------------------------------

  topEntities(size = 40) {
    return this.hits(IDX.entities, { size, sort: [{ mention_count: "desc" }] });
  }

  findEntities(name, size = 40) {
    return this.hits(IDX.entities, { size, query: { match: { name } } });
  }

  // One entity, its edges in both directions, and the entities at the other end.
  async neighborhood(id, cap = 40) {
    const [center] = await this.hits(IDX.entities, { size: 1, query: { term: { id } } });
    const edges = await this.hits(IDX.edges, {
      size: cap, query: { bool: { should: [{ term: { from_entity_id: id } }, { term: { to_entity_id: id } }], minimum_should_match: 1 } },
      sort: [{ created_at: "desc" }],
    });
    const otherIds = [...new Set(edges.map((e) => (e.from_entity_id === id ? e.to_entity_id : e.from_entity_id)))];
    const others = otherIds.length ? await this.hits(IDX.entities, { size: otherIds.length, query: { terms: { id: otherIds } } }) : [];
    const byId = new Map(others.map((o) => [o.id, o]));
    // Edges per neighbor, so a neighbor reached by several edges is drawn once.
    const nodes = otherIds.map((oid) => ({
      ...(byId.get(oid) ?? { id: oid, name: oid.slice(0, 8) }),
      edges: edges.filter((e) => e.from_entity_id === oid || e.to_entity_id === oid),
    }));
    return { center: center ?? { id, name: id.slice(0, 8) }, nodes, edgeCount: edges.length };
  }

  // ---- Health -----------------------------------------------------------

  async health() {
    const day = { field: "occurred_at", calendar_interval: "day", min_doc_count: 0, extended_bounds: { min: "now-29d/d", max: "now/d" } };
    const [ep, sem, led, entities, edges, cluster] = await Promise.all([
      this.search(IDX.episodic, {
        size: 0, track_total_hits: true,
        aggs: {
          pending: { missing: { field: "processed_at" } },
          leased: { filter: { range: { claim_lease_until: { gt: "now" } } } },
          dead: { filter: { term: { dead_lettered: true } } },
          deadReasons: { filter: { term: { dead_lettered: true } }, aggs: { r: { terms: { field: "dead_letter_reason", size: 5 } } } },
          attempts: { terms: { field: "attempts", size: 20, order: { _key: "asc" } } },
          perDay: { filter: { range: { occurred_at: { gte: "now-29d/d" } } }, aggs: { d: { date_histogram: day } } },
        },
      }),
      this.search(IDX.semantic, {
        size: 0, track_total_hits: true,
        aggs: {
          current: { filter: CURRENT },
          superseding: { filter: { exists: { field: "supersedes" } } },
          versions: { terms: { field: "extractor_version", size: 10 } },
          perDay: { filter: { range: { created_at: { gte: "now-29d/d" } } }, aggs: { d: { date_histogram: { ...day, field: "created_at" } } } },
          // Keys (subject+predicate) with the most versions over all time. The
          // RuleReconciler supersedes on an exact key match, so current facts
          // never share a key; these are the keys it did reconcile, most often.
          // It runs over all facts, superseded included: filtered to current
          // facts it is always empty.
          revised: { multi_terms: { terms: [{ field: "subject" }, { field: "predicate" }], size: 8, min_doc_count: 2 } },
        },
      }),
      this.search(IDX.ledger, { size: 0, track_total_hits: true, aggs: { phase: { terms: { field: "phase" } }, versions: { terms: { field: "extractor_version" } } } }),
      this.count(IDX.entities),
      this.count(IDX.edges),
      this.req("_cluster/health").catch(() => null),
    ]);
    const buckets = (a) => (a?.buckets ?? []).map((b) => ({ key: b.key_as_string ?? String(b.key), n: b.doc_count, keys: b.key }));
    return {
      cluster: cluster?.status ?? "unreachable",
      episodic: ep.hits.total.value,
      pending: ep.aggregations.pending.doc_count,
      leased: ep.aggregations.leased.doc_count,
      dead: ep.aggregations.dead.doc_count,
      deadReasons: buckets(ep.aggregations.deadReasons.r),
      attempts: buckets(ep.aggregations.attempts),
      eventsPerDay: buckets(ep.aggregations.perDay.d),
      semantic: sem.hits.total.value,
      current: sem.aggregations.current.doc_count,
      superseding: sem.aggregations.superseding.doc_count,
      factVersions: buckets(sem.aggregations.versions),
      factsPerDay: buckets(sem.aggregations.perDay?.d),
      revised: buckets(sem.aggregations.revised),
      ledger: led.hits.total.value,
      ledgerPhases: buckets(led.aggregations.phase),
      ledgerVersions: buckets(led.aggregations.versions),
      entities, edges,
    };
  }

  // The sidecars engram depends on that publish an HTTP health check.
  async sidecars(list) {
    return Promise.all(list.map(async (s) => {
      try { const r = await fetch(s.url); return { ...s, ok: r.ok }; } catch { return { ...s, ok: false }; }
    }));
  }
}
