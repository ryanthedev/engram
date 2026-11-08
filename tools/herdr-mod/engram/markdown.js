// Markdown renderings of engram records, for the herdr-md viewer.

const esc = (s) => String(s ?? "").replace(/\|/g, "\\|").replace(/\n/g, " ");
const day = (iso) => (iso ? String(iso).slice(0, 16).replace("T", " ") : "—");
const isStale = (f) => Boolean(f.invalid_at || f.expired_at);

function table(rows) {
  return ["| | |", "|---|---|", ...rows.filter(([, v]) => v !== undefined && v !== null && v !== "").map(([k, v]) => `| ${k} | ${esc(v)} |`)].join("\n");
}

function factItem(f) {
  const s = isStale(f) ? `~~${f.statement}~~` : f.statement;
  return `- ${s}\n  \`${esc(f.subject)}\` · \`${esc(f.predicate)}\` · \`${esc(f.object)}\`${isStale(f) ? ` · superseded ${day(f.invalid_at ?? f.expired_at)}` : ""}`;
}

function eventState(e) {
  if (e.dead_lettered) return `dead-lettered (${e.dead_letter_reason ?? "no reason"})`;
  if (e.processed_at) return `extracted ${day(e.processed_at)}`;
  return e.attempts ? `retrying (attempt ${e.attempts})` : "queued";
}

export function event(e, facts = []) {
  return [
    `# Event`,
    "",
    table([["id", `\`${e.event_id}\``], ["occurred", day(e.occurred_at)], ["state", eventState(e)], ["attempts", e.attempts ?? 0], ["agent", e.owner_agent_id], ["scope", e.scope], ["kind", e.kind], ["sources", (e.source_ids ?? []).join(", ")]]),
    "",
    "## Text",
    "",
    e.text ?? "",
    "",
    `## Facts extracted (${facts.length})`,
    "",
    facts.length ? facts.map(factItem).join("\n") : "_None._",
    "",
  ].join("\n");
}

export function fact(f, d = {}) {
  const out = [
    `# ${isStale(f) ? `~~${f.statement}~~` : f.statement}`,
    "",
    table([["subject", `\`${f.subject}\``], ["predicate", `\`${f.predicate}\``], ["object", `\`${f.object}\``], ["valid from", day(f.valid_at)], ["invalid from", f.invalid_at && day(f.invalid_at)], ["extractor", f.extractor_version], ["id", `\`${f.id}\``], ["sources", (f.source_ids ?? []).map((s) => `\`${s}\``).join(", ")]]),
    "",
    "## Version history",
    "",
  ];
  const chain = [...(d.newer ?? []).map((x) => ["superseded by", x]), ["this fact", f], ...(d.older ?? []).map((x) => ["replaced", x])];
  if (chain.length === 1) out.push("_Nothing replaced this fact, and nothing has replaced it._");
  else {
    out.push("```mermaid", "graph TD");
    chain.forEach(([k, x], i) => out.push(`  v${i}["${k === "this fact" ? "▶ " : ""}${label(x.statement, 60)}<br/>${day(x.valid_at).slice(0, 10)}"]`));
    for (let i = 0; i < chain.length - 1; i++) out.push(`  v${i} -->|supersedes| v${i + 1}`);
    out.push("```", "", ...chain.map(([k, x]) => `- **${k}:** ${factItem(x).slice(2)}`));
  }
  if (d.siblings?.length) out.push("", "## Same subject and predicate", "", ...d.siblings.map(factItem));
  if (d.sources?.length) out.push("", "## Source events", "", ...d.sources.map((e) => `> ${String(e.text ?? "").replace(/\n/g, "\n> ")}\n>\n> — \`${e.event_id}\`, ${day(e.occurred_at)}\n`));
  return out.join("\n") + "\n";
}

function label(s, n = 40) {
  const t = String(s ?? "").replace(/["\[\]{}<>|#;`]/g, " ").replace(/\s+/g, " ").trim();
  return t.length > n ? t.slice(0, n - 1) + "…" : t;
}

export function graph(g) {
  const out = [`# ${g.center.name}`, "", `${g.nodes.length} neighbors · ${g.edgeCount} edges · entity \`${g.center.id.slice(0, 12)}\``, "", "```mermaid", "graph LR"];
  out.push(`  c(["${label(g.center.name)}"])`);
  const seen = new Set();
  // herdr-md fits a diagram into ~560px of height, so a big star stays legible
  // only when trimmed; the Edges list below has every neighbor.
  const MAX = 12;
  g.nodes.slice(0, MAX).forEach((n, i) => {
    out.push(`  n${i}["${label(n.name)}"]`);
    for (const e of n.edges) {
      if (seen.has(e.id)) continue; seen.add(e.id);
      const from = e.from_entity_id === g.center.id ? "c" : `n${i}`, to = e.to_entity_id === g.center.id ? "c" : `n${i}`;
      out.push(`  ${from} -->|"${label(e.predicate, 28)}"| ${to}`);
    }
  });
  out.push("```", "", g.nodes.length > MAX ? `_Diagram shows the newest ${MAX} of ${g.nodes.length} neighbors._` : "", "## Edges", "");
  const nameOf = (id) => (id === g.center.id ? g.center.name : g.nodes.find((x) => x.id === id)?.name ?? id.slice(0, 8));
  seen.clear();
  for (const n of g.nodes) for (const e of n.edges) {
    if (seen.has(e.id)) continue; seen.add(e.id);
    out.push(`- **${esc(nameOf(e.from_entity_id))}** —\`${esc(e.predicate)}\`→ **${esc(nameOf(e.to_entity_id))}**  \n  ${e.statement ?? ""}`);
  }
  return out.join("\n") + "\n";
}

export function health(s, sidecars = []) {
  const rows = (list) => list.map((b) => `| ${esc(b.key)} | ${b.n} |`).join("\n");
  return [
    "# Engram health",
    "",
    table([["OpenSearch", s.cluster], ...sidecars.map((c) => [c.name, c.ok ? "ok" : "down"]), ["events", s.episodic], ["queued", s.pending], ["extracting", s.leased], ["dead-lettered", s.dead], ["facts (current)", s.current], ["facts (all)", s.semantic], ["facts that supersede another", s.superseding], ["entities", s.entities], ["edges", s.edges], ["ledger entries", s.ledger]]),
    "",
    "## Extraction attempts per event", "", "| attempts | events |", "|---|---|", rows(s.attempts),
    "",
    "## Extractor versions", "", "| facts | |", "|---|---|", rows(s.factVersions), "", "| ledger | |", "|---|---|", rows(s.ledgerVersions),
    "",
    "## Longest supersede chains", "", "| subject · predicate | versions |", "|---|---|", s.revised.map((b) => `| ${esc(b.keys[0])} · ${esc(b.keys[1])} | ${b.n} |`).join("\n"),
    "",
  ].join("\n");
}
