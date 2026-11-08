// engram: a visual, keyboard-driven window onto an Engram memory store.
//
//   Feed    newest episodic events, their extraction state, the facts each made
//   Search  hybrid (BM25 + vector, RRF-fused) search over events and facts,
//           with a fact's version history and its source events
//   Graph   one entity and its neighbors drawn as a radial graph; walk it
//   Health  extraction pipeline, tier sizes, ingest rate, extractor versions
//
// Open: tab.new / pane.split {mod: "engram", props: {view?, url?, embed?}}.
// Every key is also a command: `herdr-app do engram.<command>` (see ACTIONS),
// plus `engram.search:<text>` and `engram.entity:<name>`.
// `o` renders the selection as markdown in a herdr-md window (graphs as Mermaid).
// Reads OpenSearch directly (see os.js): no ACL, one person's local store.

import { View, div, PathBuilder } from "gpui-kit";
import { v_flex, h_flex, InputState, Input, v_virtual_list, VirtualListScrollHandle } from "gpui-base";
import { props, theme, settings, run, nextCommand, panes, focused, exec, home, readTextFile, writeTextFile, openOverlay } from "herdr";
import { Store } from "./os.js";
import * as md from "./markdown.js";

const MOD = "engram";
const VIEWS = ["feed", "search", "graph", "health"];
const LABEL = { feed: "Feed", search: "Search", graph: "Graph", health: "Health" };
const POLL_MS = 15000;
const ROW = 30;
const MD_DIR = () => `${home()}/.cache/engram-herdr`;

// key → action. Shift letters arrive as their capital.
const KEYS = {
  "1": "feed", "2": "search", "3": "graph", "4": "health", tab: "next-view", "shift-tab": "prev-view",
  j: "down", down: "down", k: "up", up: "up", G: "bottom", "ctrl-d": "page-down", "ctrl-u": "page-up",
  enter: "enter", l: "enter", right: "enter", h: "back", left: "back", backspace: "back",
  o: "md", O: "md-split", e: "explore", "/": "find", x: "history", r: "refresh", y: "copy", "?": "help", q: "close",
};

const HELP = [
  ["1 2 3 4 · tab", "switch view"],
  ["j k · ↑ ↓ · gg G · ctrl-d/u", "move"],
  ["enter · l", "graph: walk to node · entities: open"],
  ["h · ← · backspace", "graph: go back"],
  ["o", "open in herdr-md (graph as Mermaid)"],
  ["O", "open in herdr-md as a split pane"],
  ["e", "explore the selection's subject in the graph"],
  ["/", "search (or find an entity on Graph)"],
  ["x", "search: include superseded facts"],
  ["y", "copy the selection's id and text"],
  ["r", "refresh"],
  ["q", "close the pane"],
];

export default class Engram extends View {
  init(_props, cx) {
    const p = props() ?? {};
    this.store = new Store(p.url ?? "http://localhost:9201", p.embed ?? "http://localhost:8081");
    this.sidecarList = [
      { name: "embedder", url: `${p.embed ?? "http://localhost:8081"}/health` },
      { name: "extract shim", url: p.shim ?? "http://localhost:8088/health" },
    ];
    this.view = VIEWS.includes(p.view) ? p.view : "feed";
    this.error = null; this.flash = null; this.help = false; this.pending = ""; this.typing = false;
    this.stats = null; this.sidecars = []; this.updated = null; this.width = 0;
    this.cur = { feed: 0, search: 0, graph: 0, entities: 0 };

    this.events = []; this.seen = new Set(); this.fresh = new Set(); this.facts = new Map();
    this.query = ""; this.results = []; this.searching = false; this.keywordOnly = false;
    this.superseded = false; this.details = new Map();
    this.graph = null; this.trail = []; this.entities = []; this.entityQuery = ""; this.gsize = { width: 0, height: 0 };

    this.handle = cx.focus_handle();
    this.scroll = { feed: VirtualListScrollHandle.new(), search: VirtualListScrollHandle.new(), entities: VirtualListScrollHandle.new() };
    this.input = InputState.new({ value: "", placeholder: "Search events and facts…  (enter)" });
    this.input.on("submit", (_e, cx) => { this.runSearch(this.input.value(), cx); this.handle.focus(); });
    this.entityInput = InputState.new({ value: "", placeholder: "Find an entity…  (enter)" });
    this.entityInput.on("submit", (_e, cx) => { this.findEntities(this.entityInput.value(), cx); this.handle.focus(); });
    for (const i of [this.input, this.entityInput]) {
      i.on("focus", (_e, cx) => { this.typing = true; cx.notify(); });
      i.on("blur", (_e, cx) => { this.typing = false; cx.notify(); });
    }

    this.refresh(cx);
    cx.timer.every(POLL_MS, (cx) => this.refresh(cx));
    // Commands: "focus" from pane.go, and every action by name for the shell.
    cx.spawn(async (cx) => {
      for (;;) {
        const c = await nextCommand();
        if (c === "focus") {
          // "focus" also arrives when a popup over this pane closes; take the
          // keyboard only if this pane is still the focused one a moment later.
          cx.timer.after(60, () => { const f = panes().find((x) => x.focused); if (!f || f.mod === MOD) this.handle.focus(); });
        } else this.command(c, cx);
      }
    });
  }

  // ---- data ---------------------------------------------------------------

  // Poll what the shown view needs, plus the header numbers. Timers run while
  // hidden, so this stays at 15s and redraws only on change.
  refresh(cx, force = false) {
    cx.spawn(async (cx) => {
      try {
        const [stats, sidecars] = await Promise.all([this.store.health(), this.store.sidecars(this.sidecarList)]);
        let changed = force || JSON.stringify(stats) !== JSON.stringify(this.stats) || JSON.stringify(sidecars) !== JSON.stringify(this.sidecars);
        this.stats = stats; this.sidecars = sidecars;
        if (this.view === "feed" || !this.events.length) changed = (await this.loadFeed(cx)) || changed;
        if (!this.entities.length) { this.entities = await this.store.topEntities(60); changed = true; }
        if (this.error) { this.error = null; changed = true; }
        this.updated = new Date();
        if (force) this.say("refreshed");
        if (changed) cx.notify();
      } catch (e) { this.error = String(e.message ?? e); cx.notify(); }
    });
  }

  async loadFeed(cx) {
    const events = await this.store.recentEvents(80);
    const key = (list) => list.map((e) => `${e.event_id}|${e.processed_at}|${e.attempts}|${e.factCount}|${e.dead_lettered}`).join();
    if (key(events) === key(this.events)) return false;
    // Keep the cursor on the same event when new ones arrive above it.
    const at = this.events[this.cur.feed]?.event_id;
    if (this.seen.size) for (const e of events) if (!this.seen.has(e.event_id)) this.fresh.add(e.event_id);
    for (const e of events) this.seen.add(e.event_id);
    this.events = events; this.facts.clear();
    const i = at ? events.findIndex((e) => e.event_id === at) : 0;
    this.cur.feed = Math.max(0, i);
    this.ensureDetail(cx);
    return true;
  }

  runSearch(q, cx) {
    q = (q ?? "").trim();
    if (!q) return;
    this.query = q; this.searching = true; this.cur.search = 0; cx.notify();
    cx.spawn(async (cx) => {
      try {
        const r = await this.store.hybrid(q, { superseded: this.superseded });
        this.results = r.hits; this.keywordOnly = r.keywordOnly; this.error = null;
      } catch (e) { this.error = String(e.message ?? e); this.results = []; }
      this.searching = false; this.ensureDetail(cx); cx.notify();
    });
  }

  findEntities(q, cx) {
    this.entityQuery = (q ?? "").trim(); this.graph = null; this.cur.entities = 0;
    cx.spawn(async (cx) => {
      try { this.entities = this.entityQuery ? await this.store.findEntities(this.entityQuery, 60) : await this.store.topEntities(60); }
      catch (e) { this.error = String(e.message ?? e); }
      cx.notify();
    });
  }

  goEntity(id, cx, { push = true } = {}) {
    if (!id) return;
    if (push && this.graph) this.trail.push({ id: this.graph.center.id, cur: this.cur.graph });
    this.graphLoading = true; cx.notify();
    cx.spawn(async (cx) => {
      try { this.graph = await this.store.neighborhood(id, 36); this.cur.graph = 0; this.error = null; }
      catch (e) { this.error = String(e.message ?? e); }
      this.graphLoading = false; cx.notify();
    });
  }

  // Load the detail for the item under the cursor (feed: its facts; search:
  // a fact's history or an event's facts), once.
  ensureDetail(cx) {
    if (this.view === "feed") {
      const e = this.events[this.cur.feed];
      if (!e || this.facts.has(e.event_id)) return;
      this.facts.set(e.event_id, null);
      cx.spawn(async (cx) => {
        try { this.facts.set(e.event_id, await this.store.factsFrom(e.event_id)); } catch (err) { this.facts.set(e.event_id, { error: String(err.message ?? err) }); }
        cx.notify();
      });
    } else if (this.view === "search") {
      const h = this.results[this.cur.search];
      if (!h) return;
      const key = `${h.tier}:${h.id}`;
      if (this.details.has(key)) return;
      this.details.set(key, null);
      cx.spawn(async (cx) => {
        let d;
        try {
          if (h.tier === "semantic") {
            const [hist, sources] = await Promise.all([
              this.store.history(h),
              Promise.all((h.source_ids ?? []).slice(0, 3).map((id) => this.store.eventById(id))),
            ]);
            d = { ...hist, sources: sources.filter(Boolean) };
          } else d = { facts: await this.store.factsFrom(h.event_id) };
        } catch (err) { d = { error: String(err.message ?? err) }; }
        this.details.set(key, d); cx.notify();
      });
    }
  }

  // ---- actions ------------------------------------------------------------

  command(c, cx) {
    if (c.startsWith("search:")) { this.setView("search", cx); this.input.set_value(c.slice(7)); this.runSearch(c.slice(7), cx); return; }
    if (c.startsWith("entity:")) {
      const name = c.slice(7); this.setView("graph", cx); this.entityInput.set_value(name);
      cx.spawn(async (cx) => {
        // Engram can hold several entities with one name; take the most-mentioned exact match.
        const hits = await this.store.findEntities(name, 20).catch(() => []);
        const exact = hits.filter((h) => h.name.toLowerCase() === name.toLowerCase());
        const hit = (exact.length ? exact : hits).sort((a, b) => (b.mention_count ?? 0) - (a.mention_count ?? 0))[0];
        if (hit) this.goEntity(hit.id, cx, { push: false }); else { this.say(`no entity "${name}"`); cx.notify(); }
      });
      return;
    }
    this.act(c, cx);
  }

  act(a, cx) {
    const list = this.listLen();
    const move = (to) => {
      const k = this.cursorKey(), n = Math.max(0, Math.min(to, list - 1));
      if (n === this.cur[k]) return;
      this.cur[k] = n; this.scroll[k]?.scroll_to_item(n);
      if (this.view === "feed") this.fresh.delete(this.events[n]?.event_id);
      this.ensureDetail(cx);
    };
    switch (a) {
      case "feed": case "search": case "graph": case "health": this.setView(a, cx); break;
      case "next-view": this.setView(VIEWS[(VIEWS.indexOf(this.view) + 1) % VIEWS.length], cx); break;
      case "prev-view": this.setView(VIEWS[(VIEWS.indexOf(this.view) + VIEWS.length - 1) % VIEWS.length], cx); break;
      case "down": move(this.cur[this.cursorKey()] + 1); break;
      case "up": move(this.cur[this.cursorKey()] - 1); break;
      case "top": move(0); break;
      case "bottom": move(list - 1); break;
      case "page-down": move(this.cur[this.cursorKey()] + 10); break;
      case "page-up": move(this.cur[this.cursorKey()] - 10); break;
      case "enter": this.enter(cx); break;
      case "back": if (this.view === "graph") this.back(cx); break;
      case "md": this.openMarkdown(false, cx); break;
      case "md-split": this.openMarkdown(true, cx); break;
      case "explore": this.explore(cx); break;
      case "find":
        if (this.view !== "graph") { this.setView("search", cx); this.input.focus(); }
        else { this.graph = null; this.entityInput.focus(); }
        break;
      case "history":
        this.superseded = !this.superseded; this.details.clear();
        if (this.query) this.runSearch(this.query, cx);
        this.say(this.superseded ? "showing superseded facts" : "current facts only"); break;
      case "refresh": this.refresh(cx, true); break;
      case "copy": this.copy(cx); break;
      case "help": this.help = !this.help; break;
      case "close": { const me = panes().find((x) => x.focused && x.mod === MOD); if (me) run("pane.close", { pane: me.pane }); break; }
      default: this.say(`unknown command: ${a}`);
    }
    cx.notify();
  }

  setView(v, cx) {
    if (this.view === v) return;
    this.view = v; this.help = false;
    if (v === "feed") this.refresh(cx);
    this.ensureDetail(cx);
    cx.notify();
  }

  cursorKey() { return this.view === "graph" && !this.graph ? "entities" : this.view; }

  listLen() {
    switch (this.cursorKey()) {
      case "feed": return this.events.length;
      case "search": return this.results.length;
      case "graph": return this.graph?.nodes.length ?? 0;
      case "entities": return this.entities.length;
      default: return 0;
    }
  }

  enter(cx) {
    if (this.view === "graph") {
      if (!this.graph) this.goEntity(this.entities[this.cur.entities]?.id, cx);
      else this.goEntity(this.graph.nodes[this.cur.graph]?.id, cx);
    } else if (this.view === "feed" || this.view === "search") this.openMarkdown(false, cx);
  }

  back(cx) {
    const prev = this.trail.pop();
    if (prev) { this.goEntity(prev.id, cx, { push: false }); this.restoreCursor = prev.cur; }
    else { this.graph = null; cx.notify(); }
  }

  // From an event or fact to the graph: find the entity for its subject (or
  // the event's first fact's subject) and walk there.
  explore(cx) {
    let name = null;
    if (this.view === "search") { const h = this.results[this.cur.search]; name = h?.subject ?? this.details.get(`${h?.tier}:${h?.id}`)?.facts?.[0]?.subject; }
    if (this.view === "feed") { const f = this.facts.get(this.events[this.cur.feed]?.event_id); name = Array.isArray(f) ? f[0]?.subject : null; }
    if (!name) return this.say("nothing to explore here");
    this.command(`entity:${name}`, cx);
  }

  selection() {
    if (this.view === "feed") { const e = this.events[this.cur.feed]; return e && { kind: "event", item: e, facts: this.facts.get(e.event_id) }; }
    if (this.view === "search") { const h = this.results[this.cur.search]; return h && { kind: h.tier === "semantic" ? "fact" : "event", item: h, detail: this.details.get(`${h.tier}:${h.id}`) }; }
    if (this.view === "graph" && this.graph) return { kind: "graph", item: this.graph };
    if (this.view === "health" && this.stats) return { kind: "health", item: this.stats };
    return null;
  }

  // Render the selection as markdown and show it in herdr-md: a floating
  // window by default (touches no tab), or a split beside this pane.
  openMarkdown(split, cx) {
    const s = this.selection();
    if (!s) return this.say("nothing selected");
    cx.spawn(async (cx) => {
      try {
        let text, name;
        if (s.kind === "event") {
          const facts = Array.isArray(s.facts) ? s.facts : Array.isArray(s.detail?.facts) ? s.detail.facts : await this.store.factsFrom(s.item.event_id);
          text = md.event(s.item, facts); name = `event-${s.item.event_id}`;
        } else if (s.kind === "fact") {
          const d = s.detail && !s.detail.error ? s.detail : { ...(await this.store.history(s.item)), sources: [] };
          text = md.fact(s.item, d); name = `fact-${s.item.id.slice(0, 16)}`;
        } else if (s.kind === "graph") { text = md.graph(s.item); name = `graph-${s.item.center.id.slice(0, 16)}`; }
        else { text = md.health(s.item, this.sidecars); name = "health"; }
        const dir = MD_DIR();
        await exec("mkdir", ["-p", dir]);
        const file = `${dir}/${name.replace(/\.md$/i, "").replace(/[^A-Za-z0-9._-]+/g, "_").slice(0, 80)}.md`;
        await writeTextFile(file, text, await readTextFile(file));
        const pane = focused()?.pane;
        if (split && pane) run("pane.split", { direction: "right", mod: "herdr-md", props: { file } });
        else openOverlay({ kind: "window", key: "engram-md", mod: "herdr-md", props: { file }, width: 1000, height: 820 });
        this.say(`opened ${file.replace(home(), "~")}`); cx.notify();
      } catch (e) { this.say(`herdr-md: ${e.message ?? e}`); cx.notify(); }
    });
  }

  copy(cx) {
    const s = this.selection();
    if (!s || s.kind === "health") return this.say("nothing to copy");
    const text = s.kind === "graph" ? `${s.item.center.name} (${s.item.center.id})`
      : s.kind === "fact" ? `${s.item.id}\n${s.item.statement}` : `${s.item.event_id}\n${s.item.text}`;
    cx.spawn(async (cx) => {
      // pbcopy mangles non-ASCII without a UTF-8 locale.
      const r = await exec("/bin/sh", ["-c", 'printf %s "$1" | LANG=en_US.UTF-8 pbcopy', "sh", text]).catch((e) => ({ code: 1, stderr: String(e) }));
      this.say(r.code === 0 ? "copied" : `copy failed: ${r.stderr}`); cx.notify();
    });
  }

  say(text) { this.flash = { text, at: Date.now() }; }

  keys(e, cx) {
    if (this.typing) {
      if (e.key === "escape") { this.handle.focus(); cx.stop_propagation(); cx.notify(); }
      return;
    }
    const m = e.modifiers ?? {};
    if (m.platform || m.alt) return;
    if (this.help && e.key === "escape") { this.help = false; cx.notify(); return cx.stop_propagation(); }
    let k = m.shift && e.key.length === 1 ? (e.key_char ?? e.key.toUpperCase()) : e.key;
    if (m.control) k = `ctrl-${e.key}`;
    else if (m.shift && e.key === "tab") k = "shift-tab";
    if (this.pending === "g") { this.pending = ""; if (k === "g") { this.act("top", cx); cx.stop_propagation(); } return; }
    if (k === "g") { this.pending = "g"; return cx.stop_propagation(); }
    if (k === "escape") { if (this.view === "graph" && this.graph) this.back(cx); return; }
    const a = KEYS[k];
    if (!a) return;
    this.act(a, cx);
    cx.stop_propagation();
  }

  // ---- view ---------------------------------------------------------------

  render(cx) {
    const t = theme();
    if (this.flash && Date.now() - this.flash.at > 4000) this.flash = null;
    return v_flex().id("engram-root").relative().size_full().bg(t.background).text_color(t.foreground).text_size(13)
      .font_family(settings().font_family || "Geist")
      .track_focus(this.handle).on_key_down((e, cx) => this.keys(e, cx))
      .on_size_change((size, cx) => { const w = size.width / (settings().zoom || 1); if (Math.abs(w - this.width) > 1) { this.width = w; cx.notify(); } })
      .child(this.header(t))
      .child(this.tabs(t))
      .when(Boolean(this.error), (el) => el.child(div().px(14).py(6).bg(alpha(t.blocked, "22")).text_color(t.blocked).text_size(12).child(this.error)))
      .child(v_flex().flex_1().min_h(0).overflow_hidden().child(
        this.view === "feed" ? this.feedView(t)
          : this.view === "search" ? this.searchView(t)
          : this.view === "graph" ? this.graphView(t)
          : this.healthView(t)))
      .child(this.statusBar(t))
      .when(this.help, (el) => el.child(this.helpPanel(t)));
  }

  header(t) {
    const s = this.stats;
    const dot = !s ? t.dim : s.cluster === "green" ? t.done : s.cluster === "yellow" ? t.working : t.blocked;
    return h_flex().h(36).flex_none().px(14).gap(10).items_center().bg(t.chrome).border_b(1).border_color(t.border)
      .child(div().w(8).h(8).rounded(4).bg(dot))
      .child(div().font_semibold().child("engram"))
      .child(div().flex_1().min_w(0).truncate().text_size(12).text_color(t.muted).child(
        s && s.cluster !== "unreachable" ? `${fmt(s.episodic)} events · ${fmt(s.current)} facts · ${fmt(s.entities)} entities` : s ? "OpenSearch unreachable" : "connecting…"))
      .when(Boolean(s?.pending), (el) => el.child(badge(`${s.pending} queued`, t.working)))
      .when(Boolean(s?.leased), (el) => el.child(badge(`${s.leased} extracting`, t.working)))
      .when(Boolean(s?.dead), (el) => el.child(badge(`${s.dead} dead`, t.blocked)))
      .child(div().id("engram-help").px(6).rounded(4).cursor_pointer().text_color(t.dim).hover((x) => x.bg(t.hover).text_color(t.foreground))
        .tooltip("Keys (?)").on_click((_e, cx) => { this.help = !this.help; cx.notify(); }).child("?"))
      .child(div().id("engram-refresh").px(6).rounded(4).cursor_pointer().text_color(t.dim).hover((x) => x.bg(t.hover).text_color(t.foreground))
        .tooltip(this.updated ? `Updated ${clock(this.updated)} (r)` : "Refresh (r)")
        .on_click((_e, cx) => this.refresh(cx, true)).child("↻"));
  }

  tabs(t) {
    return h_flex().h(32).flex_none().px(10).gap(2).items_end().border_b(1).border_color(t.border)
      .children(VIEWS.map((v, i) => {
        const on = this.view === v;
        return h_flex().id(`engram-tab-${v}`).px(12).pb(7).pt(6).gap(6).cursor_pointer().text_size(12)
          .text_color(on ? t.foreground : t.muted).when(on, (el) => el.font_semibold().border_b(2).border_color(t.accent))
          .hover((x) => x.text_color(t.foreground))
          .on_click((_e, cx) => this.setView(v, cx))
          .child(div().text_size(10).text_color(t.dim).child(String(i + 1))).child(div().child(LABEL[v]));
      }));
  }

  statusBar(t) {
    const hints = {
      feed: "j/k move · o open · e explore · y copy",
      search: "/ search · j/k move · o open · e explore · x history",
      graph: this.graph ? "j/k pick · enter walk · h back · o mermaid · / find" : "j/k move · enter open · / find",
      health: "o open as markdown · r refresh",
    }[this.view];
    return h_flex().h(24).flex_none().px(12).gap(10).items_center().border_t(1).border_color(t.border).bg(t.chrome).text_size(11)
      .when(this.handle.is_focused(), (el) => el.child(div().w(6).h(6).rounded(3).bg(t.accent)))
      .child(div().flex_1().min_w(0).truncate().text_color(this.flash ? t.foreground : t.dim).child(this.flash?.text ?? hints))
      .child(div().text_color(t.dim).child("? keys"));
  }

  helpPanel(t) {
    return div().absolute().top(76).right(16).w(Math.max(260, Math.min(460, this.width - 32))).p(14).rounded(10).bg(t.popover).border_1().border_color(t.input).shadow_md()
      .child(v_flex().gap(6)
        .child(div().font_semibold().child("Keys"))
        .children(HELP.map(([k, d]) => h_flex().gap(10).text_size(12)
          .child(div().w(150).flex_none().text_color(t.accent).child(k)).child(div().flex_1().min_w(0).text_color(t.muted).child(d))))
        .child(div().pt(4).text_size(11).text_color(t.dim).child("From a shell: herdr-app do engram.<action>, engram.search:<text>, engram.entity:<name>")));
  }

  // Master–detail: the list beside its detail when wide, above it when narrow.
  split(t, list, detail) {
    const wide = this.width >= 820;
    return (wide ? h_flex() : v_flex()).items_stretch().flex_1().min_h(0).size_full().overflow_hidden()
      .child(v_flex().when(wide, (el) => el.w("46%").h_full().border_r(1).border_color(t.border)).when(!wide, (el) => el.h("45%").w_full().border_b(1).border_color(t.border)).flex_none().child(list))
      .child(v_flex().flex_1().min_w(0).min_h(0).overflow_hidden().child(detail));
  }

  list(id, n, key, row) {
    return div().flex_1().min_h(0).w_full().h_full().child(v_virtual_list(id, n, ROW, key, (range) => {
      const out = [];
      for (let i = range.start; i < range.end; i++) out.push(row(i));
      return out;
    }).track_scroll(this.scroll[id]).size_full()
      // Rows can't hold click handlers (they're rebuilt every frame); the list
      // reports the clicked row's key instead.
      .on_item_click((k, cx) => {
        for (let i = 0; i < n; i++) if (key(i) === k) { this.pick(id, i, cx); break; }
      }));
  }

  pick(id, i, cx) {
    this.handle.focus();
    this.cur[id] = i;
    if (id === "feed") this.fresh.delete(this.events[i]?.event_id);
    if (id === "entities") this.goEntity(this.entities[i]?.id, cx);
    this.ensureDetail(cx);
    cx.notify();
  }

  rowShell(id, on, t) {
    return h_flex().id(id).w_full().flex_none().h(ROW).px(10).gap(10).items_center().cursor_pointer()
      .bg(on ? t.selected : "#00000000").when(on, (el) => el.border_l(2).border_color(t.accent))
      .hover((x) => x.bg(on ? t.selected : t.hover));
  }

  // ---- Feed ----

  feedView(t) {
    if (!this.events.length) return empty(t, this.stats ? "No events yet." : "Loading…");
    const list = this.list("feed", this.events.length, (i) => this.events[i].event_id, (i) => {
      const e = this.events[i], on = i === this.cur.feed, st = eventState(e, t);
      return this.rowShell(`ev-${e.event_id}`, on, t)
        .child(div().w(6).h(6).rounded(3).flex_none().bg(this.fresh.has(e.event_id) ? t.accent : "#00000000"))
        .child(div().w(34).flex_none().text_size(11).text_color(t.dim).child(ago(e.occurred_at)))
        .child(div().flex_1().min_w(0).truncate().text_color(on ? t.foreground : t.muted).child(oneLine(e.text)))
        .child(div().flex_none().text_size(11).text_color(e.factCount ? t.ansi4 : t.dim).child(e.factCount ? `${e.factCount}f` : "—"))
        .child(div().w(8).h(8).rounded(4).flex_none().bg(st.color));
    });
    return this.split(t, list, this.eventDetail(this.events[this.cur.feed], this.facts.get(this.events[this.cur.feed]?.event_id), t));
  }

  eventDetail(e, facts, t) {
    if (!e) return empty(t, "");
    const st = eventState(e, t);
    return v_flex().id("engram-detail").flex_1().min_h(0).size_full().overflow_y_scroll().p(14).gap(10)
      .child(h_flex().gap(8).items_center().flex_wrap()
        .child(badge(st.label, st.color))
        .child(div().text_size(11).text_color(t.dim).child(`${day(e.occurred_at)} ${(e.occurred_at ?? "").slice(11, 16)}`))
        .child(div().text_size(11).text_color(t.dim).child(`attempts ${e.attempts ?? 0}`))
        .child(div().text_size(11).text_color(t.dim).child(e.owner_agent_id ?? "")))
      .when(Boolean(e.dead_letter_reason), (el) => el.child(div().text_size(12).text_color(t.blocked).child(e.dead_letter_reason)))
      .child(div().text_size(13).line_height(1.55).child(clip(e.text, 3000)))
      .child(div().text_size(11).text_color(t.dim).child(e.event_id))
      .child(facts === null || facts === undefined ? div().text_size(12).text_color(t.dim).child("Loading facts…")
        : facts.error ? div().text_color(t.blocked).child(facts.error)
        : section(t, facts.length ? `Facts extracted (${facts.length})` : "No facts extracted", facts.map((f) => factLine(f, t)), facts.length ? "e: explore the first subject in the graph" : ""));
  }

  // ---- Search ----

  searchView(t) {
    const bar = h_flex().flex_none().px(12).py(8).gap(8).items_center()
      .child(h_flex().flex_1().h(32).px(10).gap(8).items_center().rounded(8).bg(alpha(t.input, "33")).border_1().border_color(this.typing ? t.accent : t.input)
        .child(div().text_color(t.dim).child("⌕"))
        .child(Input.new(this.input).flex_1().h(28).text_size(13).text_color(t.foreground)))
      .child(div().id("engram-sup").px(8).h(28).flex().items_center().rounded(6).cursor_pointer().text_size(11)
        .bg(this.superseded ? alpha(t.ansi5, "33") : t.surface).text_color(this.superseded ? t.ansi5 : t.muted)
        .tooltip("Include superseded and expired facts (x)")
        .on_click((_e, cx) => this.act("history", cx)).child(this.superseded ? "◉ history" : "○ history"));
    const body = this.searching ? empty(t, "Searching…")
      : !this.results.length ? empty(t, this.query ? "No matches." : "Press / to search. Ranking fuses keyword and vector hits per tier, like engram search.")
      : this.split(t, this.list("search", this.results.length, (i) => `${this.results[i].tier}:${this.results[i].id}`, (i) => {
        const h = this.results[i], on = i === this.cur.search, sem = h.tier === "semantic", stale = sem && (h.invalid_at || h.expired_at);
        return this.rowShell(`hit-${h.tier}-${h.id}`, on, t)
          .child(div().w(44).flex_none().child(badge(sem ? "fact" : "event", sem ? t.ansi4 : t.ansi6)))
          .child(div().flex_1().min_w(0).truncate().text_color(stale ? t.dim : on ? t.foreground : t.muted).when(Boolean(stale), (el) => el.line_through())
            .child(oneLine(sem ? h.statement : h.text)))
          .child(div().flex_none().text_size(11).text_color(t.dim).child(day(sem ? h.valid_at : h.occurred_at).slice(2)));
      }), this.resultDetail(this.results[this.cur.search], t));
    return v_flex().flex_1().min_h(0).size_full().child(bar)
      .when(this.keywordOnly && this.results.length > 0, (el) => el.child(div().px(14).pb(4).text_size(11).text_color(t.working).child("Embedder unreachable: keyword results only.")))
      .child(v_flex().flex_1().min_h(0).child(body));
  }

  resultDetail(h, t) {
    if (!h) return empty(t, "");
    const d = this.details.get(`${h.tier}:${h.id}`);
    if (h.tier === "episodic") return this.eventDetail(h, d?.facts ?? (d?.error ? { error: d.error } : null), t);
    const body = v_flex().id("engram-detail").flex_1().min_h(0).size_full().overflow_y_scroll().p(14).gap(10)
      .child(h_flex().gap(6).flex_wrap().child(chip(h.subject, t.ansi4)).child(chip(h.predicate, t.ansi5)).child(chip(h.object, t.ansi2)))
      .child(div().text_size(14).line_height(1.5).when(Boolean(h.invalid_at || h.expired_at), (el) => el.line_through().text_color(t.dim)).child(h.statement))
      .child(h_flex().gap(12).flex_wrap().text_size(11).text_color(t.dim)
        .child(div().child(`valid ${day(h.valid_at)}`))
        .when(Boolean(h.invalid_at), (el) => el.child(div().text_color(t.blocked).child(`invalid ${day(h.invalid_at)}`)))
        .child(div().child(h.extractor_version ?? ""))
        .child(div().child(h.id.slice(0, 12))));
    if (!d) return body.child(div().text_size(12).text_color(t.dim).child("Loading history…"));
    if (d.error) return body.child(div().text_color(t.blocked).child(d.error));
    return body
      .child(section(t, "Version history", [
        ...d.newer.map((f) => labeled("superseded by", factLine(f, t), t)),
        ...d.older.map((f) => labeled("replaced", factLine(f, t), t)),
      ], !d.newer.length && !d.older.length ? "Nothing replaced this fact, and nothing has replaced it." : ""))
      .when(d.siblings.length > 0, (el) => el.child(section(t, "Same subject and predicate", d.siblings.map((f) => factLine(f, t)))))
      .when(d.sources.length > 0, (el) => el.child(section(t, "Source events", d.sources.map((e) =>
        div().text_size(12).text_color(t.muted).line_height(1.45).child(`${day(e.occurred_at)}  ${clip(oneLine(e.text), 300)}`)))));
  }

  // ---- Graph ----

  graphView(t) {
    const bar = h_flex().flex_none().px(12).py(8).gap(8).items_center()
      .when(this.trail.length > 0 || Boolean(this.graph), (el) => el.child(div().id("engram-back").px(8).h(28).flex().items_center().rounded(6).cursor_pointer()
        .bg(t.surface).text_color(t.accent).hover((x) => x.bg(t.hover))
        .on_click((_e, cx) => this.back(cx)).child(this.trail.length ? `← ${this.trail.length}` : "← entities")))
      .child(h_flex().flex_1().h(32).px(10).gap(8).items_center().rounded(8).bg(alpha(t.input, "33")).border_1().border_color(this.typing ? t.accent : t.input)
        .child(div().text_color(t.dim).child("◎"))
        .child(Input.new(this.entityInput).flex_1().h(28).text_size(13).text_color(t.foreground)));
    return v_flex().flex_1().min_h(0).size_full().child(bar).child(v_flex().flex_1().min_h(0).child(this.graph ? this.graphCanvas(t) : this.entityPicker(t)));
  }

  entityPicker(t) {
    if (!this.entities.length) return empty(t, this.entityQuery ? "No entities match." : "Loading entities…");
    return v_flex().flex_1().min_h(0).size_full()
      .child(div().px(14).pb(4).text_size(11).text_color(t.dim).child(this.entityQuery ? `Entities matching "${this.entityQuery}"` : "Most-mentioned entities · enter to open"))
      .child(v_flex().flex_1().min_h(0).child(this.list("entities", this.entities.length, (i) => this.entities[i].id, (i) => {
        const e = this.entities[i], on = i === this.cur.entities;
        return this.rowShell(`ent-${e.id}`, on, t)
          .child(div().flex_1().min_w(0).truncate().text_color(on ? t.foreground : t.muted).child(e.name))
          .child(div().flex_none().text_size(11).text_color(t.dim).child(`${e.mention_count ?? 0} mentions`));
      })));
  }

  graphCanvas(t) {
    const g = this.graph, z = settings().zoom || 1;
    if (this.restoreCursor !== undefined && !this.graphLoading) { this.cur.graph = Math.min(this.restoreCursor, Math.max(0, g.nodes.length - 1)); this.restoreCursor = undefined; }
    const W = this.gsize.width / z, H = this.gsize.height / z;
    const cx0 = W / 2, cy0 = H / 2, n = g.nodes.length;
    const R = Math.max(80, Math.min(W * 0.8, H) / 2 - 30);
    // Two rings when crowded, so labels don't sit on each other.
    const pos = g.nodes.map((node, i) => {
      const ring = n > 14 && i % 2 ? 0.6 : 1;
      const a = (i / Math.max(n, 1)) * Math.PI * 2 - Math.PI / 2;
      return { node, i, x: cx0 + Math.cos(a) * R * ring * (W > H ? 1.45 : 1), y: cy0 + Math.sin(a) * R * ring };
    });
    const out = PathBuilder.stroke(1.2), inc = PathBuilder.stroke(1.2), hot = PathBuilder.stroke(2.4);
    let nOut = 0, nIn = 0, nHot = 0;
    for (const p of pos) {
      const isOut = p.node.edges.some((e) => e.from_entity_id === g.center.id);
      const path = p.i === this.cur.graph ? (nHot++, hot) : isOut ? (nOut++, out) : (nIn++, inc);
      path.move_to(cx0, cy0).line_to(p.x, p.y);
    }
    const layer = (b, c) => div().absolute().top(0).left(0).size_full().child(window.paint_path(b.build(), c));
    const canvas = div().id("engram-graph").relative().flex_1().min_h(0).overflow_hidden()
      .on_size_change((size, cx) => { if (Math.abs(size.width - this.gsize.width) > 1 || Math.abs(size.height - this.gsize.height) > 1) { this.gsize = size; cx.notify(); } })
      .when(W > 0 && nOut > 0, (el) => el.child(layer(out, alpha(t.accent, "70"))))
      .when(W > 0 && nIn > 0, (el) => el.child(layer(inc, alpha(t.ansi5, "70"))))
      .when(W > 0 && nHot > 0, (el) => el.child(layer(hot, t.foreground)))
      // The selected node last, so it sits above any label it overlaps.
      .when(W > 0, (el) => el.children([...pos.filter((p) => p.i !== this.cur.graph), ...pos.filter((p) => p.i === this.cur.graph)].map((p) => this.graphNode(p, t))))
      .when(W > 0, (el) => el.child(div().absolute().left(cx0 - 100).top(cy0 - 17).w(200).h(34).px(12).flex().items_center().justify_center()
        .rounded(17).bg(t.accent).text_color(t.accent_foreground).font_semibold().child(div().truncate().child(g.center.name))))
      .when(Boolean(this.graphLoading), (el) => el.child(div().absolute().top(8).right(12).text_size(11).text_color(t.dim).child("loading…")))
      .child(div().absolute().bottom(6).left(12).text_size(11).text_color(t.dim)
        .child(n ? `${n} neighbors · ${g.edgeCount}${g.edgeCount >= 36 ? "+" : ""} edges · accent lines go out, the others come in` : "No edges for this entity."));
    return v_flex().flex_1().min_h(0).size_full().child(canvas).child(this.edgePanel(g.nodes[this.cur.graph], t));
  }

  graphNode(p, t) {
    const on = p.i === this.cur.graph;
    return div().id(`gn-${p.node.id}`).absolute().left(p.x - 75).top(p.y - 12).w(150).h(24).px(8).flex().items_center().justify_center()
      .rounded(12).cursor_pointer().text_size(11)
      .bg(on ? t.raised : t.surface).border_1().border_color(on ? t.foreground : t.border).text_color(on ? t.foreground : t.muted)
      .on_hover((h, cx) => { if (h && this.cur.graph !== p.i) { this.cur.graph = p.i; cx.notify(); } })
      .on_click((_e, cx) => { this.handle.focus(); this.goEntity(p.node.id, cx); })
      .child(div().truncate().child(p.node.name));
  }

  // The statements behind the selected neighbor's edges.
  edgePanel(node, t) {
    const g = this.graph;
    const nameOf = (id) => (id === g.center.id ? g.center.name : g.nodes.find((x) => x.id === id)?.name ?? id.slice(0, 8));
    return v_flex().id("engram-edges").flex_none().max_h(180).overflow_y_scroll().px(14).py(8).gap(6).border_t(1).border_color(t.border).bg(t.chrome)
      .child(div().text_size(11).text_color(t.dim).child(node ? `${node.name} · enter to walk there` : "Select a neighbor"))
      .children((node?.edges ?? []).map((e) => v_flex().gap(1)
        .child(h_flex().gap(6).text_size(11)
          .child(div().max_w(200).truncate().text_color(t.accent).child(nameOf(e.from_entity_id)))
          .child(div().text_color(t.ansi5).child(`—${e.predicate}→`))
          .child(div().max_w(200).truncate().text_color(t.accent).child(nameOf(e.to_entity_id))))
        .child(div().text_size(12).text_color(t.muted).line_height(1.4).child(clip(e.statement ?? "", 400)))));
  }

  // ---- Health ----

  healthView(t) {
    const s = this.stats;
    if (!s) return empty(t, "Loading…");
    const tiles = [
      ["Events", fmt(s.episodic), `${fmt(s.pending)} queued · ${fmt(s.leased)} extracting`],
      ["Facts", fmt(s.current), `${fmt(s.semantic - s.current)} superseded or expired`],
      ["Graph", fmt(s.entities), `entities · ${fmt(s.edges)} edges`],
      ["Ledger", fmt(s.ledger), s.ledgerPhases.map((b) => `${fmt(b.n)} ${b.key}`).join(" · ")],
    ];
    const retried = s.attempts.filter((b) => Number(b.key) > 1).reduce((a, b) => a + b.n, 0);
    return v_flex().id("engram-health").flex_1().min_h(0).size_full().overflow_y_scroll().p(14).gap(14)
      .child(h_flex().flex_wrap().gap(10).children(tiles.map(([k, v, sub]) => v_flex().w(180).flex_grow(1).p(12).gap(2).rounded(8).bg(t.surface)
        .child(div().text_size(11).text_color(t.dim).child(k))
        .child(div().text_size(22).font_semibold().child(v))
        .child(div().text_size(11).text_color(t.muted).truncate().child(sub)))))
      .child(card(t, "Services", h_flex().flex_wrap().gap(14)
        .child(status(t, "OpenSearch", s.cluster, s.cluster === "green" ? t.done : s.cluster === "yellow" ? t.working : t.blocked))
        .children(this.sidecars.map((c) => status(t, c.name, c.ok ? "ok" : "down", c.ok ? t.done : t.blocked)))))
      .child(card(t, "Events ingested per day · last 30 days", bars("ev", s.eventsPerDay, t.ansi6, t)))
      .child(card(t, "Facts extracted per day · last 30 days", bars("fa", s.factsPerDay, t.ansi4, t)))
      .child(card(t, `Extraction attempts per event · ${fmt(retried)} retried · ${fmt(s.dead)} dead-lettered`,
        v_flex().gap(8).child(hbars(s.attempts.map((b) => ({ ...b, key: `${b.key}×` })), t.working, t))
          .children(s.deadReasons.map((r) => div().text_size(11).text_color(t.blocked).child(`${r.n} dead: ${r.key}`)))))
      .child(h_flex().flex_wrap().gap(14)
        .child(div().flex_1().min_w(240).child(card(t, "Facts by extractor version", hbars(s.factVersions, t.ansi4, t))))
        .child(div().flex_1().min_w(240).child(card(t, "Ledger by extractor version", hbars(s.ledgerVersions, t.ansi5, t)))))
      .child(card(t, `Longest supersede chains · ${fmt(s.superseding)} facts supersede another`,
        v_flex().gap(4).child(div().text_size(11).text_color(t.dim).child("Keys (subject + predicate) with the most versions. The reconciler supersedes on an exact key match, so a predicate with many true values (one strategy, many trailers) retires its own siblings. Click to inspect."))
          .children(s.revised.map((b, i) => h_flex().id(`rev-${i}`).gap(8).px(4).rounded(4).text_size(12).cursor_pointer().hover((x) => x.bg(t.hover))
            .on_click((_e, cx) => { this.superseded = true; this.command(`search:${b.keys[0]} ${b.keys[1]}`, cx); })
            .child(div().w(28).flex_none().text_color(t.ansi5).child(`${b.n}×`))
            .child(div().flex_1().min_w(0).truncate().child(`${b.keys[0]}  ·  ${b.keys[1]}`))))));
  }
}

// ---- helpers ----------------------------------------------------------------

function eventState(e, t) {
  if (e.dead_lettered) return { label: "dead-lettered", color: t.blocked };
  if (e.processed_at) return { label: "extracted", color: t.done };
  if (e.claim_lease_until && Date.parse(e.claim_lease_until) > Date.now()) return { label: "extracting", color: t.working };
  return { label: e.attempts ? `retry ${e.attempts}` : "queued", color: t.idle };
}

function factLine(f, t) {
  const stale = f.invalid_at || f.expired_at;
  return h_flex().gap(8).items_start().text_size(12)
    .child(div().flex_none().text_color(stale ? t.dim : t.ansi4).child(stale ? "◌" : "●"))
    .child(v_flex().flex_1().min_w(0).gap(1)
      .child(div().line_height(1.45).text_color(stale ? t.dim : t.foreground).when(Boolean(stale), (el) => el.line_through()).child(f.statement ?? ""))
      .child(div().text_size(11).text_color(t.dim).truncate().child(`${f.subject} · ${f.predicate} · ${f.object}`)));
}

function labeled(label, el, t) {
  return v_flex().gap(2).child(div().text_size(10).text_color(t.ansi5).child(label)).child(el);
}

function badge(text, color) {
  return div().px(6).py(1).rounded(4).text_size(10).text_color(color).bg(alpha(color, "22")).text_center().child(text);
}

function chip(text, color) {
  return div().px(8).py(2).rounded(10).max_w(300).truncate().text_size(11).text_color(color).bg(alpha(color, "1f")).child(text ?? "");
}

function section(t, title, rows, note = "") {
  return v_flex().gap(6).pt(4)
    .child(div().text_size(11).font_semibold().text_color(t.dim).child(title))
    .children(rows)
    .when(Boolean(note), (el) => el.child(div().text_size(11).text_color(t.dim).child(note)));
}

function card(t, title, body) {
  return v_flex().p(12).gap(10).rounded(8).bg(t.surface)
    .child(div().text_size(12).font_semibold().text_color(t.muted).child(title)).child(body);
}

function status(t, name, label, color) {
  return h_flex().gap(6).items_center().text_size(12)
    .child(div().w(8).h(8).rounded(4).bg(color)).child(div().child(name)).child(div().text_color(t.dim).child(label));
}

// Vertical bars for a daily series; the tallest is 64px.
function bars(id, series, color, t) {
  if (!series?.length) return div().text_size(11).text_color(t.dim).child("No data.");
  const max = Math.max(1, ...series.map((b) => b.n));
  const total = series.reduce((a, b) => a + b.n, 0);
  return v_flex().gap(4)
    .child(h_flex().h(64).gap(2).items_end().children(series.map((b, i) => div().id(`bar-${id}-${i}`).flex_1().rounded(2)
      .h(Math.max(2, Math.round((b.n / max) * 64))).bg(b.n ? color : t.border).tooltip(`${day(b.key)}: ${b.n}`))))
    .child(h_flex().justify_between().text_size(10).text_color(t.dim)
      .child(div().child(day(series[0].key))).child(div().child(`${fmt(total)} total · peak ${fmt(max)}/day`)).child(div().child("today")));
}

// Horizontal bars for a breakdown.
function hbars(list, color, t) {
  if (!list?.length) return div().text_size(11).text_color(t.dim).child("No data.");
  const max = Math.max(1, ...list.map((b) => b.n));
  return v_flex().gap(5).children(list.map((b) => h_flex().gap(8).items_center().text_size(12)
    .child(div().w(44).flex_none().text_color(t.muted).child(b.key))
    .child(div().flex_1().h(10).rounded(3).bg(alpha(t.border, "66")).child(div().h(10).rounded(3).bg(color).w(`${Math.max(1, Math.round((b.n / max) * 100))}%`)))
    .child(div().w(52).flex_none().text_color(t.dim).child(fmt(b.n)))));
}

// Theme colors may already carry alpha (#rrggbbaa): replace it, don't append.
function alpha(c, aa) { return `${String(c).slice(0, 7)}${aa}`; }

function empty(t, text) { return div().p(20).text_size(12).text_color(t.dim).child(text); }
function fmt(n) { return String(n ?? 0).replace(/\B(?=(\d{3})+(?!\d))/g, ","); }
function oneLine(s) { return (s ?? "").replace(/\s+/g, " ").trim(); }
function clip(s, n) { return s && s.length > n ? s.slice(0, n - 1) + "…" : (s ?? ""); }
function day(iso) { return iso ? String(iso).slice(0, 10) : ""; }
function clock(d) { return [d.getHours(), d.getMinutes(), d.getSeconds()].map((x) => String(x).padStart(2, "0")).join(":"); }

function ago(iso) {
  const s = Math.max(0, (Date.now() - Date.parse(iso)) / 1000);
  if (s < 60) return "now";
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  if (s < 86400) return `${Math.floor(s / 3600)}h`;
  if (s < 86400 * 30) return `${Math.floor(s / 86400)}d`;
  return `${Math.floor(s / 86400 / 30)}mo`;
}
