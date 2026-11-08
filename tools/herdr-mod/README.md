# engram for Herdr

A native [Herdr](https://herdr.dev) desktop pane that shows an Engram memory store: what agents are writing, what got extracted from it, how facts supersede each other, and whether the pipeline is healthy. Keyboard-first, clickable, and drivable from a shell.

| View | What it shows |
|---|---|
| **1 Feed** | The newest 80 episodic events with extraction state (dot: extracted, extracting, queued or retrying, dead-lettered) and fact count. The detail panel shows the selected event's text and every fact extracted from it. New arrivals get an accent marker. Polls every 15 s. |
| **2 Search** | Hybrid search over events and facts: BM25 plus kNN (k-nearest-neighbor vector search) per tier, fused with reciprocal rank fusion, the same shape as `engram search`. A fact's detail shows its version chain, siblings on the same subject and predicate, and its source events. `x` includes superseded facts, which show struck through. |
| **3 Graph** | One entity and its neighbors as a radial graph, drawn natively. `j`/`k` picks a neighbor, `enter` walks to it, `h` goes back. The bottom panel shows the statements behind the selected edges. |
| **4 Health** | Tier sizes, OpenSearch, embedder and extract-shim status, events and facts per day, extraction attempts and dead letters, extractor versions for facts and the ledger, and the longest supersede chains. |

`o` opens the selection as rendered markdown in [herdr-md](https://github.com/ryanthedev/herdr-md), in a floating window. `O` opens it as a split pane instead. Facts render their version chain as a Mermaid diagram, and the graph renders its neighborhood. The files are written to `~/.cache/engram-herdr/`. Press `?` in the pane for every key.

## Install

```sh
tools/herdr-mod/scripts/dev-sync.sh        # copies into ~/.config/herdr-app/mods/engram and runs herdr-app check
herdr-app do tab.new --name engram --mod engram
```

Install a copy, not a symlink: Herdr doesn't hot-reload a symlinked mod. `o` needs the `herdr-md` mod installed.

Props, all optional: `{view: "feed"|"search"|"graph"|"health", url: "http://localhost:9201", embed: "http://localhost:8081", shim: "http://localhost:8088/health"}`.

## Drive it from a shell

Every key is also a command, sent to every shown copy:

```sh
herdr-app do engram.search                          # also feed, graph, health, next-view
herdr-app do engram.down                            # up, top, bottom, page-down, enter, back
herdr-app do "engram.search:how should mods handle focus"
herdr-app do "engram.entity:herdr"                  # most-mentioned entity with that name
herdr-app do engram.md                              # open the selection in herdr-md
```

## How it reads data

The mod reads the live store's OpenSearch directly (`localhost:9201` in the local compose stack, **not** 9200, the dev store) and embeds queries through the embed server on `:8081`. It doesn't use gRPC or a token, because Herdr's `exec` environment has neither `engram` on `PATH` nor `ENGRAM_TOKEN`.

That means **it bypasses engram's ACL** (access control) and sees every tenant's records. It's a local tool for one person's store, not a client to hand to a team.

| File | Role |
|---|---|
| `engram/main.js` | The view: four tabs, master/detail lists, keys and commands. |
| `engram/os.js` | Queries: feed, hybrid search, version history, graph neighborhood, health aggregations. |
| `engram/markdown.js` | Markdown and Mermaid renderings for herdr-md. |

## Gotchas hit building it

- Rows of a `v_virtual_list` can't take `on_click`; use `on_item_click((key, cx))` on the list. The error appears only inside the row renderer, so the list renders empty.
- `h_flex` centers children vertically. A master/detail split needs `items_stretch()`, or the list column collapses to zero height.
- Theme colors can already carry alpha (`#ffffff24`). Replace the alpha with `alpha(c, "33")` instead of appending to the string.
- `flex_grow` takes a number.
- Current facts never share a subject + predicate key (the reconciler supersedes exact matches), so a duplicate-key count over current facts is always 0. The Health panel counts chains over all facts instead.
- herdr-md hardcodes `~/.config/herdr-app` for Mermaid output, so diagrams stay blank in a Herdr window started with another `HERDR_APP_HOME`.
