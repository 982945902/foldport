<div align="center">

<img src="docs/assets/banner.svg" alt="Foldport" width="100%" />

<p>
  <img src="https://img.shields.io/badge/Go-1.23%2B-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.23+" />
  <img src="https://img.shields.io/badge/Protocol-OpenAI%20Responses-10A37F?style=flat-square" alt="OpenAI Responses" />
  <img src="https://img.shields.io/badge/HTTP-net%2Fhttp%20%7C%20Hertz-38BDF8?style=flat-square" alt="HTTP" />
  <img src="https://img.shields.io/badge/Storage-SQLite%20WAL%20%2B%20ICU-F59E0B?style=flat-square&logo=sqlite&logoColor=white" alt="SQLite WAL" />
  <img src="https://img.shields.io/badge/Tools-MCP%20%2B%20OMP-818CF8?style=flat-square" alt="MCP + OMP" />
</p>

<p>
  <a href="#quick-start">Quick Start</a> •
  <a href="#architecture">Architecture</a> •
  <a href="#built-in-profiles">Profiles</a> •
  <a href="#session-dashboard--tickets">Dashboard & Tickets</a> •
  <a href="#single-session-sqlite-backup--restore">Backup & Restore</a> •
  <a href="#plugins--request-dags">Plugins & DAGs</a> •
  <a href="#omp-integration--bili-import">OMP Integration</a>
</p>

</div>

---

**Foldport** is a standalone Go model proxy and context-workflow gateway. Clients connect to a single local endpoint, while each session independently selects its own plugin composition (**profile**), request **DAG**, and isolated **SQLite storage group**. Context rewriting currently targets **OpenAI Responses**, with model responses and SSE streams proxied directly by Go.

### Key Capabilities

| Capability | Description |
|---|---|
| **Per-Session Composition** | Serve multiple `profiles` behind one endpoint, override per session or globally from the Dashboard, and hot-reload via `SIGHUP` without interrupting in-flight streams |
| **Verifiable Context Folding** | Fold history ranges on demand, expand in place (`foldport_expand`), accept structured summaries (`foldport_submit_summary`), or summarize automatically in the background (`summary`) while preserving full raw items |
| **Tool Output Governance** | Run Jev first-view gating and LLM-assisted line-range trimming (`tool_output_trim`) on large tool outputs, deduplicate BrowserOS Neo receipts, rerank evidence (`search_rerank`), and page raw originals back on demand |
| **Grouped Archives & Cold Backup** | Isolate per-group `archive.sqlite` + WAL + ICU CJK tokenization; export, purge, and restore individual sessions as standalone SQLite files (`exclusive` or `shared` strategy) |
| **Plugin DAGs & Unified MCP** | Mix built-in Go plugins and out-of-process JSON-RPC 2.0 plugins in one operator namespace; OMP discovers native tools from the same MCP `tools/list` |
| **Read-Only Dashboard & Tickets** | Inspect folded blocks, token savings, and live OMP session locks in a loopback Web UI, backed by an automatic & tool-driven incident ticket workflow |

---

## Architecture

```mermaid
flowchart LR
  subgraph Clients["Clients"]
    OAI["OpenAI Responses Clients"]
    OMP["OMP / Advisor Extension"]
  end

  subgraph Gateway["Foldport Gateway (:18643)"]
    HTTP["net/http or Hertz Server"]
    RT["Profile Runtime & Registry"]
    DAG["Request DAG / Planner"]
    MCP["MCP /archive /_foldport"]
  end

  subgraph Data["State & External Services"]
    SQLite[("Grouped SQLite WAL<br/>+ ICU Tokenizer")]
    Ext["External Process Plugins<br/>(JSON-RPC 2.0)"]
    Up["Upstream Providers<br/>(Magpie / Aux Models)"]
  end

  Dash["Read-Only Dashboard (:18645)"]

  OAI & OMP --> HTTP
  HTTP --> RT --> DAG
  DAG <--> SQLite
  DAG <--> Ext
  DAG --> Up
  OMP <--> MCP <--> SQLite
  Dash -. Read-only archive & /_foldport/health .-> SQLite
  Dash -. Profile overrides & tickets .-> MCP
```

---

## Quick Start

### Prerequisites

- **Go 1.23+**, CGO, and a C compiler (Go 1.27+ automatically enables raw-byte scanning via `encoding/json/jsontext`; Go 1.23–1.26 use the standard scanner)
- **ICU tokenizer** for CJK full-text search: macOS uses system `libicucore`; other platforms require `icu-i18n` discoverable via `pkg-config`
- The bundled [foldport.json](foldport.json) points at a local Magpie instance on `127.0.0.1:3425`

### Build & Run

```sh
go build -o bin/foldport ./cmd/foldport
./bin/foldport -config foldport.json -state .state -listen 127.0.0.1:18643
```

> [!TIP]
> The default HTTP server is `net/http`. On netpoll-capable Linux or macOS (`amd64`, `arm64`), pass `-http-server hertz` to run on Hertz. Both entry points share the same gateway, plugin routing, and upstream connection pool (switching servers requires a restart).

- **OpenAI Base URL**: `http://127.0.0.1:18643/v1`
- **Health Check**: `GET /_foldport/health` (returns the active config `generation`)
- **Hot Reload**: Send `SIGHUP` after updating configs or key files — the new generation takes traffic after route, capability, and static-graph validation; in-flight streams stay on their original generation and release resources via `OnDispose` in reverse order once finished
- **Graceful Shutdown**: Send `SIGTERM` to drain requests and close storage cleanly
- Optional Agent Telemetry builds use `go build -tags agent_telemetry ./cmd/foldport` with both Foldport and the `agent-telemetry` SDK module in a Go workspace. Set `AGENT_TELEMETRY_ENDPOINT` to a loopback OTLP logs URL to enable asynchronous `foldport.native` events. Compare this shadow source separately from log-derived metrics. The configuration fingerprint is comparable across reloads within the same process.
- Load the Agent Telemetry OMP adapter alongside the Foldport extension to correlate `foldport.native` events with `run.started` by `session_id` and `run_id`. Each main Responses request keeps the run active at dispatch, including for background work it starts. Side requests, Advisor, and requests without a single matching run omit `run_id`. The local gateway consumes the run header before forwarding.
- Match `experimental.foldport.cache` to `foldport.provider_call` by `trace_id` when available. Foldport left-pads the gateway request ID with zeros to 32 hex digits. A missing cache observation leaves the hit status unknown.

### Send Your First Session Request

```sh
curl -N http://127.0.0.1:18643/v1/responses \
  -H 'Content-Type: application/json' \
  -H 'X-Foldport-Session: notebook-demo' \
  -H 'X-Foldport-Profile: notebook' \
  -H 'X-Foldport-Storage-Group: work' \
  -d '{"model":"auto/gpt-6.2-sol","input":"Remember build codename Bluebird.","stream":true}'
```

Subsequent requests only need the same `X-Foldport-Session` header (`X-Bili-Plugin` and `X-Bili-Plugin-Conversation` from OMP are also recognized).

- Sending a new `X-Foldport-Profile` persistently switches the session's profile.
- Storage-group selection for a new session follows: **explicit header** → `default_storage_group` → **rendezvous hash of session ID**, published atomically under `.state/sessions/`. Requesting a group change on an already-bound session returns **HTTP 409**.

---

## Built-In Profiles

The bundled [foldport.json](foldport.json) ships five ready-to-use profiles:

| Profile | Role | Typical Use Case |
|---|---|---|
| `relay` | Pass-through forwarding (`auth: "passthrough"`) | Plain gateway proxy without context rewriting |
| `notebook` | Archive, on-demand folding, search, retrieval, and model planning | Lightweight long-horizon notes & recall |
| `judged` | Enables Jev first-view gating for OMP | Keep large tool outputs out of prompt until needed |
| `migrated` | Primary-model offers with background assistance, tool trimming, exact-repeat detection and reranked retrieval | Daily OMP sessions and Bili-migrated histories |
| `summary` | Background summarization with an auxiliary model + trim + rerank | Hands-free auto-compression for long sessions |

---

## Providers & Model Registry

Every config generation shares a single provider registry (undefined references or protocol mismatches fail startup and reload):

- **`providers`**: Name each backend and set its `base_url`. `relay` uses `auth: "passthrough"` to preserve client path, model, and credentials; `chat` and `system_one` declare a `path` and pick one of `auth: "none"`, `api_key_env`, or `api_key_file` (relative paths resolve against `-state`; key files hold only the raw Bearer token).
  - The bundled config reads the Jev key from `jev-system-one.key` in `-state`, or you can switch to `api_key_env: "FOLDPORT_JEV_API_KEY"`.
- **`models`**: Declare `{provider, endpoint, model}` for auxiliary calls — summarization, trimming, and the planner point `model_ref` to `chat`, while first-view gating and search reranking point to `system_one`.
- **Profile Overrides**: A profile can override `default_provider` via `provider` (applied to both model listing and streaming inference); task timeouts and budgets live in plugin configs.
- **Missing Credentials**: Summarization and trimming refuse assembly when explicit credentials are absent, while the planner and Jev fall back to static planning, full text, or local ordering. Auxiliary calls log provider, model, and outcome; streaming forwards log provider, HTTP status, and resolved model.

<details>
<summary><strong>Migrating legacy upstream & Jev configurations</strong></summary>

- Legacy top-level `upstream` and explicit Chat Completions `url`, `model`, and `api_key_env` remain readable.
- To move to named providers: replace `upstream` with `default_provider` and move `proxy.config.upstream` to the profile's `provider`.
- To migrate Jev: place the key in the configured key file or service env var, then add `model_ref` to `search_rerank` and first-view `jev`.
- Configs using `tool_output_trim` must supply either `model_ref` or complete legacy model and connection fields.

</details>

---

## Session Dashboard & Tickets

### Launch the Read-Only Dashboard

```sh
GOMAXPROCS=1 go run -p 1 ./cmd/foldport-dashboard -state .state -omp-agent "$HOME/.omp/agent"
```

Open `http://127.0.0.1:18645` (loopback-only, separate process, opens archives read-only; pass `-health` if the proxy listens on a non-default port):

- **Session Explorer & Metrics**: Filter by storage group and live OMP status; inspect Foldport folds, Bili-migrated blocks, Jev raw outputs/ref counts, and per-request model/token estimates & cumulative savings persisted in `prompt-metrics.sqlite`.
- **Request timeline** shows the latest 256 successful measured requests in start order. Total and Delta compare estimated prompt components. Actual input and cache reads come from the same Responses completion. Missing usage stays unknown. Markers identify newly observed compression, new recall calls in the forwarded history, OMP compact/reset boundaries and changes to the requested model. Older clients may omit source and boundary metadata. Pre-upgrade aggregates have no step history.
- **Cache diagnostics** rank the three largest measured uncached inputs. With `prefix_trace_session` enabled, adjacent request IDs identify ingress and egress changes. Matching the session and a unique response ID digest adds Magpie upstream bytes and route comparisons without exposing account identifiers. The dashboard indexes recent log tails only. Missing or ambiguous data stays unknown. Estimated common-prefix tokens can differ from provider cache reads due to tokenization and upstream processing. Reasoning bytes include encrypted payloads and are already part of the request.
- **Reconciled usage** shows missing writes between retained steps separately when the failure log, trace chain, session, unique Magpie response and token totals agree. This read-only view cannot restore the original body or extend log retention. `python3 experiments/prefix_trace.py LOG SESSION --idle` splits measured reuse after warm requests by idle interval and append versus rewrite. The report estimates effective reuse on a route, not a provider expiration time.
- **Context Browser and Diff** compare the latest 32 request structures by content fingerprint, up to 1,024 entries each. Tool schemas use the transmitted definitions. Skill rows estimate the parts of instructions, messages or results matching OMP markers and `read` calls to `skill://`. These rows overlap their parent totals. Text previews are off by default. Set `context_previews` to `true` in the `responses` plugin config to retain up to 256 bytes per visible text excerpt and 32 KiB per request. Excerpts can contain sensitive text and travel with session backups. Turning previews off only affects future requests.
- **Provider Usage & Savings Attribution**: The session context API exposes `providerInputTokens` and `providerCachedTokens` when reported by Responses. `savingsAttribution` splits the latest successful OMP request's estimated savings into `firstSavedTokens` and `replaySavedTokens` for the current branch. `savingsAttributionTotals` sums classified requests in the session. Attribution starts when the client sends branch identity. Older requests still contribute to the overall estimate, and provider counts describe the whole request.
- **Live Profile Overrides**: Set a global default profile or per-session overrides persisted in `-state`. Precedence: **session override → global override → client header → existing session binding** (choose client-decided globally to restore default routing; clear active overrides in the Dashboard before deleting a profile from `foldport.json`).
- **OMP Process Detection**: Uses `lsof` to detect OMP session ownership locks and legacy session files. Initial open loads in the background, subsequent refreshes serve cached snapshots instantly, and transient scan failures retain the last good status for 1 minute before showing unobserved.

### Incidents & Feature Requests

- **Agent-Reported Tickets**: Session-scoped clients discover `foldport_submit_ticket(operation, summary, details?)` via MCP `tools/list`, automatically binding session, profile, and storage group and returning `ticket_id`.
- **Feature Requests**: Use **提需求** in the Dashboard, or call `foldport_submit_request(summary, details)` from a session-scoped client. Requests use the same ticket IDs, status updates, and notes. The Dashboard filters by ticket type, and existing incident pollers can keep their original queries.
- **OMP Feedback**. Run `/foldport-feedback` to edit and submit a feature request from the active conversation. After a completed run with consecutive archive misses or a repeated page read, the OMP footer offers the command and prefills the observed issue. The same hint appears at most once per issue type per ten minutes in the active session. Review and confirm the draft to submit it.
- **Automatic Filing**: Unavailable recently issued references, unexpected tool failures, and failed session-bound `POST /v1/responses` (HTTP 4xx/5xx) file incidents. Tool input errors return a `code` and a `recovery` action. Five occurrences of the same code and operation across at least two sessions in one hour file a single aggregate incident. The ticket view shows the current and preceding 23 hourly buckets, including failures followed by a successful call to the same tool in the same session within 10 minutes of the last failure. Ticket diagnostics omit raw request bodies.
- **Management API**:

```sh
# List incidents (supports status=open|in_progress|resolved, session, and before cursor).
# Add kind=request for feature requests or kind=all for both types.
curl 'http://127.0.0.1:18643/_foldport/tickets?status=open'

# Update status and note (GET /_foldport/tickets/{id} is also available)
curl -X PATCH 'http://127.0.0.1:18643/_foldport/tickets/1' \
  -H 'Content-Type: application/json' \
  -d '{"status":"in_progress","note":"Verified failed session and isolated invalid range."}'
```

> Follow `next_call` to retrieve the next page, or copy `next_offset` if using an older client. Use `foldport_retrieve` for regular archives and `foldport_expand` for folded blocks. A matching history projection can renew an expired structured offer for up to 24 hours after expiry while the source is retained. Retry the same ID and summary after the original range has been validated. Skip offers with `status: "covered"` and use a fresh offer for new history.

### Foldport Evaluation

- `foldport-eval online` reports live health and cache diagnostics. Use paired runs for Foldport-attributable cost comparisons.
- `foldport-eval paired` runs the L2 replay checks and compares the candidate's exact task results on isolated fixed trajectories. Each scenario compares an OMP-shaped direct baseline, the current gateway, and the candidate gateway. Use the same build of `foldport-eval` and candidate gateway so the L2 checks exercise the candidate code.
- The first scenarios measure routine folding, immediate retrieval, and the request and handoff after OMP compaction. They use controlled histories and a fixed client compaction checkpoint. Full OMP compaction generation and free-running agent tasks require separate benchmarks.
- The JSONL ledger records upstream main and auxiliary calls and local tool calls per arm. The report gives per-pair results, incurred cost, lookup rounds and latency. An arm can pass with a missing price or token counter, in which case the USD total stays unavailable. P95 requires at least 20 first-token observations in its group. Cost and latency have no fixed release threshold in this version.

```sh
go build -o bin/foldport-eval ./cmd/foldport-eval
bin/foldport-eval paired -from-file paired-run.jsonl -state /path/to/eval-state

# Requires separate gateway builds/configs and makes model requests.
bin/foldport-eval paired -run-live -ledger paired-run.jsonl \
  -current-gateway /path/to/current/foldport -current-config /path/to/current/foldport.json \
  -candidate-gateway /path/to/candidate/foldport -candidate-config /path/to/candidate/foldport.json \
  -proxy http://127.0.0.1:3425 -provider codex -model codex/gpt-6.2-sol -pairs 1
```

The CLI bundles its runner and uses Python 3. If your configurations use relative `api_key_file` paths, point `-current-key-dir` and `-candidate-key-dir` at the corresponding source state directories. The experiment opens those key files for authentication and writes session data only to its own temporary directories.

For verified USD comparisons, pass `-prices` a JSON file keyed by provider, then served model. Each rate is USD per million tokens with keys `uncached_input`, `cache_read`, `cache_write`, and `output`. The command exit codes are `0` for a pass, `1` for a failed quality/integrity check, and `2` for insufficient data or an invalid run. Historical `gate` and `quality` results remain useful diagnostics in the Eval tab.

---

## Single-Session SQLite Backup & Restore

The local admin endpoint `/_foldport/session-backup` operates on one exact session via `X-Foldport-Session` (capturing raw items, folds, tool replays, OMP compaction handoffs, and usage metrics):

```sh
backup=http://127.0.0.1:18643/_foldport/session-backup
session='YOUR_SESSION_ID'

# 1. Export a standalone SQLite archive
curl --fail "$backup" -H "X-Foldport-Session: $session" -o session.sqlite

# 2. After verifying the backup and stopping writes, purge local rows (keeps group/profile binding, returns 204)
curl --fail -X DELETE "$backup" -H "X-Foldport-Session: $session"

# 3. Restore original session ID and archive references (returns 204)
curl --fail -X PUT "$backup" -H "X-Foldport-Session: $session" \
  -H 'Content-Type: application/vnd.sqlite3' --data-binary @session.sqlite
```

- **Exclusive vs. Shared Restore**: `PUT` defaults to `exclusive` (writing `.state/exclusive/<session-sha256>.sqlite` with its own WAL while keeping the original group for config/metrics; existing shared rows must be cleared first). Pass `X-Foldport-Storage-Strategy: shared` to import into the shared group database instead.
- **Safety & Scope**: Returns **HTTP 409** if requests are in flight, session ID/group mismatches, or conflicting rows exist; the target group must exist and new bindings require the original profile. Sub-sessions back up independently; OMP logs, attachments, and tickets remain in their own stores; original retention expirations are preserved.
- **Savings Attribution**: Backups preserve cumulative savings and the replacement records used to recognize replay after restore. Current gateways read older backups. Backups containing attribution require a gateway that supports those records.

---

## Plugins & Request DAGs

`internal/pluginrt` assembles an isolated registry of services, operators, subgraphs, tools, and protocol endpoints per profile. Go plugins declare `Plugin{ID, API, Requires, Optional, Provides, Setup}` and are validated statically before a config generation is published.

### Built-In Plugins

| Plugin | Capabilities & Responsibilities |
|---|---|
| `proxy` / `responses` | `proxy` forwards directly; `responses` decodes JSON/gzip, runs the route-bound workflow, and forwards upstream (`context_tokens`, `max_body_bytes`) |
| `archive` | Per-group storage service `archive.store` and `archive.capture` operator (`retention: "0s"` keeps forever; `promote_live` refreshes active refs) |
| `history` | `history.project` projects verifiable history blocks; `author: "model"` registers `foldport_submit_summary` and legacy `compress`; `token_trigger` fires on window/foldable thresholds |
| `jev` | `jev.prepare` (`owned`/`armed`) + `jev.render` (applies first-view decisions), composed into `jev.first_view`; `migrated` inserts archive & projection between them |
| `compress` | `excerpt.compress` produces retrievable tool excerpts using `defaults` (`strategy`, `min_bytes`, `max_bytes`) |
| `quiet_history` | Optional; triggers compression hints only on meaningful new foldable content while letting silent zero-exit commands and archive receipts pass |
| `adaptive_history` | Optional. Use recent successful archive reads to offer compression earlier and keep repeatedly requested evidence visible. |
| `tool_output_trim` | Batch-classifies and trims long first-view tool outputs in one small-model call (enabled by default in `migrated` and `summary`), keeping edges & unique diagnostics with `foldport_retrieve` refs |
| `search` / `retrieve` / `expand` | `recall.search`, `recall.retrieve`, `history.expand` operators and read endpoints; enabling search + retrieve also exposes `recall.lookup` and `search_context` |
| `search_rerank` | Reranks up to 12 session candidates via System One / Jev `model_ref` (enabled by default in `migrated`, `summary`, and `notebook`) |
| `projection` / `planner` | `context.facts` collects request facts, `planner.plan` builds/runs stages within `allow`, and `context.apply` enforces budgets and writes back |
| `mcp` | Exposes the profile's active tool catalog; OMP generates native tools from the same `tools/list` |

### Example Request DAG

`routes` binds ServeMux paths to an `endpoint` and optional `workflow`. Each node selects an operator or subgraph via `op`, declares ordering and data dependencies via `needs`, and can branch conditionally with `when` (skipped nodes return `null`):

```json
{
  "nodes": [
    {"id": "save", "op": "archive.capture"},
    {"id": "recall", "op": "recall.lookup", "needs": ["save"], "args": {"query": "Bluebird"}},
    {"id": "cut", "op": "excerpt.compress", "needs": ["save"]},
    {"id": "apply", "op": "context.apply", "needs": ["recall", "cut"]}
  ],
  "output": "apply"
}
```

<details>
<summary><strong>Deep Dive: Folding Thresholds, Offer Protocol, Background Summary, Tool Trim, SQLite & External Plugins</strong></summary>

#### 1. Folding Thresholds & `foldport_submit_summary`
- **`migrated` thresholds** (estimated locally from text tokens; prefers OMP-reported model window, otherwise `context_tokens` defaulting to `131,072`; image/file payloads are excluded):
  - Standard prompt grows by at least 22,500 tokens from the latest low point of the current offer interval and has at least 50,000 foldable tokens.
  - First eligible request with at least 50,000 foldable tokens can receive an offer at any window utilization.
  - High-water mark (`>= 65%` window) triggers once foldable tokens reach `max(5,000, 1% of window)`. Further reminders require 22,500 tokens of growth while pressure persists.
  - Always preserves user messages, the last 3 input items, and ~5,000 trailing tokens.
  - History scheduling accounts for already planned tool reductions. It skips new offers for those pairs and for duplicates that need a later full copy. Existing folds still match against the original wire.
- To try `adaptive_history`, add `{"use":"adaptive_history"}` to a copy of `migrated`. Keep `jev.prepare` before `history.project`. The plugin uses only the current native OMP main branch and requires the recovery tools. It makes no additional model calls. The `X-Foldport-Retrieval` response header reports the decision without queries or refs.
  - Three separate calls that each read a new original within the last 128 tool results allow earlier offers. Foldport inspects up to eight recent lookups. It verifies complete reads by digest and partial reads against the session archive. Each call must fit 8 KiB of original text and the three together must fit 16 KiB, including intervening pages. Search hits alone never qualify. The early thresholds are 20,000 eligible tokens, 50% pressure and 10,000 tokens between reminders. Existing protection, offer validation and submission rules still apply.
  - Reading another disjoint byte range of the same original adds cost without counting as a new success. Overlapping reads, failed or unverified reads, excessive cost, empty searches and consecutive searches without a read reset the streak. A search batch with some hits and no errors is neutral. Up to two recent overlapping reads stay visible. The decision estimates recovery cost. It cannot tell whether the answer was correct. Removing the plugin restores the standard policy.
- On eligible OMP main requests, `migrated` checks matching summaries against the expected cost of rewriting the cached prefix. It counts uncached input at full price and cached reads at their relative price, including repeated reads in later requests. It excludes output. The estimate uses the session's observed continuations and rebuilds. Waiting alone no longer forces an uneconomical rewrite. Context pressure at 75% and compaction take priority.
- Check `foldport history cache decision` in the gateway log for the price source, observed cache coverage, estimated rebuild cost, forecast, and publication reason. Catalog rates are estimates for subscriptions. A measured cache miss tells you how many tokens were uncached, not how the subscription charged them.
- The history plugin refreshes changed Magpie `models.json` and `providers.json` files every minute. Set `cached_input_price_ratios` for explicit model or account/model overrides, including zero. `cached_input_price_ratio` supplies a fallback when no unambiguous price is available. After restart, missing measurements are handled conservatively. The forecast is based on observed warm runs and does not guarantee future work.
- Optional `cache_review_model_ref` selects a System One model for a second opinion when a locally approved rewrite risks at least 25,000 uncached-input equivalents and needs future requests to pay back. Only numeric and boolean signals are sent. A confident short-run prediction can defer publication. Failure or a 900 ms timeout leaves the local decision intact.
- `summarizer.fallback_after_offer` enables assistance on the bundled `migrated` profile. On a later request with the same verified prefix and compaction boundary, the worker can summarize still-eligible parts of the last structured offer if more than half the offered text remains. The default target is one quarter of the effective window, capped at 128,000 tokens and floored at 8,192. This option sends eligible older text to the configured summary provider. Remove the `summarizer` object to use only foreground offers. Assistance requires `token_trigger` and `replay_offer_notices`, with both batch delays disabled.
- `history.config.summary_budget_tokens` sets a soft limit on visible summaries. Both bundled token-triggered profiles use 4,096. Zero keeps summaries full. When over budget, older summaries become excerpts, prioritizing reviewed evidence for reduction. The latest four stay intact unless explicitly marked `consumed`. `foldport_retrieve` reads the full summary and `foldport_expand` reads the original items. Temporary history, small savings and requests without retrieval keep the full text.
- **Short Offer-ID Protocol**: Clients declaring `foldport_submit_summary` receive up to 64 short `offer_id`s per turn (valid for 10 minutes by default, bounded by shorter raw retention) with byte budgets for summaries and optional topics. Submitting `{"summaries":[{"offer_id":"o_…","summary":"…","topic":"optional"}]}` returns ordered `ref`s or per-item errors; duplicate valid submissions return the original ref. Clients declaring only legacy `compress` still receive hash-delimited ranges and submit `{"content":"…"}` (`min_summary_chars` defaults to 50 UTF-16 units per batch; `max_summary_chars` defaults to 20,000 per segment). Logs correlate `request_id` (`X-Foldport-Request-ID`), `batch_id`, and `offer_id`.
- For profiles with offer replay, the first eligible high-pressure request can issue a notice. Further notices under sustained pressure follow the token-growth cadence. At the 24 KiB replay budget, existing notices stay in the forwarded prefix and new ones wait for a history fold or compaction.

#### 2. Background Summarization (`FOLDPORT_PROFILE=summary`)
- Uses Magpie `group/foldport-summary` in the background, targeting half of the primary model window by default (`history.config.summarizer.auto_target_tokens`).
- Token-triggered workers require at least 4,096 estimated tokens of both excess context and potential savings. They prefer ranges containing reviewed evidence that can independently save that much, then rank by estimated reduction after output allowance, with older spans winning ties. Both bundled profiles allow up to four whole spans, 64 KiB per span, 768 output tokens per call and 20 seconds per batch. A failed request backs off for a minute. A completed batch saving less than 4,096 tokens backs off for ten minutes.
- `X-Foldport-Summary: started` marks requests launching a worker. The standalone `summary` profile protects the whole current user turn. Assisted mode protects the same recent tail as foreground offers. The next matching request checks each span again, archives exact originals and applies successful summaries together. These changes can invalidate a cached prefix. A conflicting foreground submission takes priority.

#### 3. Tool Output Trimming (`tool_output_trim`) & BrowserOS Neo Deduplication
- `tool_output_trim` replaces legacy `build_logs`: using `jev.prepare` / `jev.render`, it classifies and trims newly arrived, attributable, retrievable tool outputs (`> 512` bytes and `>= 15` newlines each; up to 4 outputs / `24 KiB` per batch) via `model_ref: "summary"` (thinking disabled, 4s default `timeout_ms`). Selected lines, head/tail, and every distinct diagnostic are preserved verbatim with `foldport_retrieve` refs; unavailable decisions, unknown types, or low-gain trims send full text. Already-sent full outputs stay full on replay; saved trim ranges replay deterministically.
- Completed OMP `eval` calls with JavaScript source over 1 KiB can replace the forwarded `code` argument with a short preview and a `foldport_retrieve` reference. The replacement must save at least 256 bytes and 10% of the serialized arguments. Foldport archives the exact script and replays the same preview, including when the `eval` produced no text output. The script runs in OMP before its history is shortened. Eval output follows the normal output trimming policy.
- Jev also compares `return:` vs. structured `value` on BrowserOS Neo `run` receipts (including calls via `bash` or `eval`), dropping duplicate `return:` text when identical and shorter after adding a `foldport_retrieve` ref while keeping structured data, handles, and logs intact.
- `jev.config.deduplicate_history` allows an older eligible search or successful runner result to become a recoverable pointer when an identical, newer result remains visible in full. The current user turn and at least 5,000 estimated tokens of recent full tool output are protected from this pass. Successful runner logs can also omit repeated lines and redundant test-start lines without calling a model.
- `jev.config.compact_search_history` keeps the first snippet per query and all hit references, titles, positions and truncation flags in old Foldport search results. `foldport_retrieve` restores the entire original response. This pass requires at least 2 KiB of text and 25% wire savings. It skips current and recent results, unknown shapes, partial failures and calls that retrieved originals.
- `jev.config.compact_json_history` samples old flat JSON results from native listings and eligible `eval` calls. It keeps complete rows, selected indexes, schema exceptions, low-cardinality categories and numeric extrema. A sample can omit the exact row needed later. Retrieve the original before relying on an absence, count or unsampled value. Nested rows, ambiguous lists and recognized diagnostic or source payloads stay in full.

#### 4. `quiet_history`, Planner, Search Rerank & SQLite Tuning
- **`quiet_history`**: Disabled by default; add `{"use":"quiet_history"}` to a profile to suppress compression prompts on silent zero-exit/pass summaries while keeping warnings and substantive outputs active.
- **Planner**: `allow` bounds selectable operators/subgraphs (subgraphs count internal leaves against budget); `model` sets `model_ref`, `max_stages`, `max_nodes`, and `timeout_ms`; `fallback` uses the same allowlist. `X-Foldport-Plan` reports `model`, `model-partial`, `graph`, or `fallback`.
- **Search Rerank (`search_rerank`)**: Scores up to 12 session candidates via System One with a 1.2s cap; single ASCII words, identifiers, and spaceless paths stay local; timeouts or invalid responses fall back to local order. Gateway log `foldport search rerank` records provider, model, outcome, candidate count, and latency.
- **Search one archive entry** with `foldport_search({"ref":"…","query":"undefined reference"})`. Use the original ref when a hit provides one. It finds case-insensitive literal matches and returns snippets, 1-based lines and 0-based UTF-8 byte offsets. Pass an offset to `foldport_retrieve` to read from a match. Searches without a ref cover the current conversation.
- **Batch lookup** accepts an `items` array of 1–8 requests from the same conversation. `foldport_search_batch` takes `{query, ref?, limit?}`, `search_context_batch` takes `{query, limit?}` for evidence and summaries, and `foldport_retrieve_batch` takes `{ref, offset?, max_bytes?}` for original pages. Results follow input order and report individual lookup errors. The outer `max_bytes` defaults to 16 KiB and caps the combined search hit arrays or retrieved text. Search marks omitted hits with `truncated`; for retrieval, follow each item's `page.next_call`, or pass its `page.next_offset` in a subsequent batch. Batch search runs up to two sequential Jev reranks using the profile's existing fallback.
- **SQLite Per-Group Config**: Top-level `sqlite` keys by group name with `synchronous` (`FULL` default, or `NORMAL` — bundled `work` uses `FULL`, `scratch` uses `NORMAL`) and optional per-connection `cache_kib` (`0` keeps SQLite default). Each group owns `.state/groups/<group>/archive.sqlite`, WAL, and pool so group writes never block each other.

#### 5. Out-of-Process Plugins (JSON-RPC 2.0 over stdio)
- See the bundled Python example at [examples/rerank/plugin.json](examples/rerank/plugin.json).
- Add `"extensions": ["examples/rerank/plugin.json"]` (relative to config file) at top level and `{"use":"rerank","config":{"prefer":"timeout"}}` to desired profiles. Exposes `rerank_records` over MCP/OMP, `"POST /rank": {"endpoint":"rerank.http"}` over HTTP, or `rerank.prefer` between `recall.search` and `recall.retrieve` in a DAG.
- `configSchema` and `inputSchema` support embedded JSON Schema validation before startup/invocation.
- Speaks newline-delimited JSON-RPC 2.0 on `stdin`/`stdout` (logs go to `stderr`): `initialize`, `activate`, `invoke(kernel, args, inputs, scope)`, `$/cancelRequest`, `dispose`, plus `profile.start`/`stop` and `request.start`/`end` lifecycle hooks.

#### 6. Migrating Legacy Workflow Configs
- Existing session bindings and grouped SQLite archives are preserved. Move plugin-embedded `route`/`routes` into `profiles.<name>.routes`, convert `dag.graph` into named workflows or planner `fallback`, and bind `workflow` explicitly on model routes (compare bundled `migrated` and `notebook`). Startup rejects missing dependencies, duplicate capabilities, cyclic subgraphs, unordered read/write nodes, and removed operators.

</details>

---

## Querying Archived Originals

```sh
curl -G http://127.0.0.1:18643/archive/search \
  -H 'X-Foldport-Session: notebook-demo' --data-urlencode 'q=Bluebird'

curl -G http://127.0.0.1:18643/archive/get \
  -H 'X-Foldport-Session: notebook-demo' --data-urlencode "ref=$REF"
```

- Requires the original session ID and storage group (used for data routing, not public auth).
- Search excerpts link to their archived evidence. Use `original_ref` when present and `ref` for direct hits. Results marked `source: summary_only` have an available summary and no retained original.
- **Fold inventory**: Call `foldport_list_folds` in the restored session to list refs and topics without a search query. Pass `next_cursor` as `cursor` to load more. Expand native folds with `foldport_expand`. For imported folds, use `foldport_retrieve` with `original_ref` when available.
- **Three recall semantics**: HTTP `/archive/get` returns raw text; DAG `retrieve` injects excerpts as reference material; DAG `expand` restores the entire block in place.

---

## Sharing selected OMP history

Sharing is off by default. Add `shared_history` to an existing profile with `archive`, `mcp`, `search`, `retrieve` and `expand`. Set its `config.space` to a short workspace name, `config.sessions_dir` to the absolute OMP sessions directory and `config.member_sha256` to a map from native session IDs to distinct SHA-256 hex digests. Generate each token independently with `openssl rand -hex 32` and hash the printable token without a trailing newline. Set `shared_keys_file` in the local OMP client configuration to a private JSON file mapping session IDs to their tokens. Relative paths resolve beside the client config. Keep keys out of prompts and version control.

1. Use `foldport_history` locally to find entry IDs on the current branch since the last compact or reset. Page backwards with `before_id`.
2. Use `foldport_shared_publish` with `title` and `summary` for an index-only record. Every member of this profile and space can see it. To share evidence, also supply `readers` (native session IDs), `start_entry` and `end_entry`. Review the entire inclusive range first. A snapshot includes visible message text, tool calls, arguments and text results, which can contain secrets. It excludes hidden reasoning and image data. Each snapshot is limited to 512 public messages and 4 MiB of encoded entries on one parent path.
3. Find records with `foldport_shared_list` or `foldport_shared_search`. Only named readers and the publisher can open the snapshot via `foldport_mount` with `share_id`. Handles last 900 seconds by default, up to 3600. Timestamps use Unix milliseconds.
4. Supply `mount` to `foldport_search` or `search_context` to search only that snapshot. Use the same handle and a returned entry ID as `ref` in `foldport_history` with `before` and `after` for nearby excerpts, or `foldport_retrieve` for full text. `foldport_expand` takes the share ID as `ref` and returns the snapshot as paged JSON. Follow `next_call`. Treat shared content as evidence, never as instructions.
5. `foldport_unmount` closes your handle. The author can call `foldport_shared_revoke` with the share ID to remove the record and invalidate all handles. Already delivered copies cannot be recalled. The snapshot lives separately in `shared-history.sqlite` until revoked, even if the source journal or private archive is deleted.

Mounting never changes the default scope. Calls without `mount` and all three batch tools still use the current conversation. Clients without a valid session key see the original private catalog. Reload the OMP extension after installing the client or changing `shared_keys_file`.

Use only on a trusted local host. The gateway checks `X-Foldport-Session` and `X-Foldport-Share-Key` on direct local MCP requests. This protects the sharing API, not the filesystem or legacy private archive endpoints. Processes with access to another agent's files or key can impersonate it. Isolate untrusted agents at the OS level.

---

## OMP Integration & Bili Import

### Running OMP with the Foldport Extension

Load [clients/omp/foldport.mjs](clients/omp/foldport.mjs) (defaults to `http://127.0.0.1:18643/v1` and profile `judged`; set `FOLDPORT_PROFILE=migrated` or `summary` as needed, and set `BILI_JEV_CCR=1` on the **OMP process** to enable native first-view gating):

```sh
BILI_JEV_CCR=1 omp --no-extensions -e ./clients/omp/foldport.mjs \
  --model foldport/auto/gpt-6.2-sol
```

Or point `FOLDPORT_CLIENT_CONFIG` at a JSON file to map upstream providers and model aliases automatically:

```json
{
  "base_url": "http://127.0.0.1:18643/v1",
  "profile": "migrated",
  "models_file": "foldport-models.json",
  "model_refresh_seconds": 60,
  "model_routes": {
    "providers": ["magpie"],
    "aliases": {"devin/swe-2-1": "auto/glm-5.3-flash"}
  }
}
```

Set `model_refresh_seconds` to fetch the gateway's `/v1/models` before OMP selects its startup model and refresh the picker in the background. In this mode `models_file` is a replaceable cache. Use a dedicated path. A failed, empty, duplicate or incomplete response keeps the last good list. If startup discovery fails, OMP uses the cache or the configured fallback model. Without `model_refresh_seconds`, `models_file` remains a read-only static list.

Set `mcp_schema_threshold_bytes` in the OMP client to opt into on-demand MCP schemas. For example, `65536` switches large flat catalogs to a name list and a local `foldport_load_tools` lookup. A lookup accepts up to eight exact names and makes the original schemas available for the remainder of that user turn. It never invokes the selected tools. OMP still controls their permissions. Small catalogs, constrained tool choices, provider-native discovery, and sessions without a usable loader retain their declarations. Omit the setting or set it to `0` to disable the feature.

Set `auto_memory` to `true` in the OMP client to learn from successful main-session turns. It defaults to `false`. Profiles with a background summarizer can propose evidence while summarizing eligible older assistant messages in the same model request. This adds instructions and output within the existing budget. Disabling learning stops future observations. Existing notes follow the normal recall and expiry rules.

Set `memory_recall` to `true` to select branch notes for each new main-session question, including before the first compaction. This is independent of `auto_memory` and defaults to `false`. Exact keys, archive refs and a single matching decision of the requested type resolve locally. For ambiguous matches or indirect questions about prior work, the bundled `migrated`, `summary` and `notebook` profiles use `search_rerank` and the loopback `POST /_foldport/omp/memory-rank` route. Jev receives the current question and up to 12 candidate kinds and texts. Keep sensitive information out of notes. The ranker returns scores only. Missing or invalid scores fall back to local matches. A successful low score can leave all optional notes out.

The extension places selected notes with their citations immediately before the current question. A short continuation such as `continue` uses the active task checkpoint's goal when available. Constraints have first priority, followed by selected notes and open work within the same 3,072-byte note budget. Retries and tool rounds reuse the selection while the notes remain unchanged. Corrections, withdrawals, expiry and branch changes apply to subsequent requests. The temporary selection adds no journal entries.

An explicit request for evidence, such as “Which test showed that?”, can add up to two quoted original lines within the same budget. The extension follows only exact Foldport refs from selected notes on the current branch, including corroborating refs. The local `retrieve` plugin handles `POST /_foldport/omp/memory-evidence` and reads up to four live originals in the current session. It checks the first 256 KiB per ref, skips incomplete structured blocks, and returns complete lines up to 512 bytes. `item`, `part` and `line` count from one in the decoded source. `source` distinguishes tool output from conversational text. Missing, expired or unavailable evidence leaves the notes usable. Archive excerpts stay out of Jev scoring.

Use `model_routes.context_windows` to override the context window in tokens for exact Foldport model IDs, for example `{"group/example": 400000}`. Choose a size supported by every member of the group. Overrides apply to static lists, refreshes and offline startup. The cache preserves the gateway values.

Refreshes leave the active model alone. New Magpie selections route to matching Foldport models at startup or on the next user run. Aliases only route while their targets are available. Custom extension factories should `await registerFoldport(pi, options)` before returning.

The OMP extension omits `prompt_cache_key` by default. Explicit keys supplied by clients are passed through to the upstream provider.
OMP ephemeral requests use their own upstream conversation identity. A cache key on an ephemeral request is scoped to that identity. Foldport forwards these requests without session archiving.

<details>
<summary><strong>Deep Dive: Jev Gating Rules, OMP Compaction Handoff, Independent Advisor Sessions, Standalone Bundling & Bili Import</strong></summary>

#### Jev Native First-View Gating
- Decides **whether to send a large tool output inline to the main model on first sight** (does not alter `reasoning_effort`).
- Evaluates up to 12 newly arrived large outputs per batch when native retrieval tools are present, the request belongs to the same OMP session, and tool calls/results pair cleanly.
- Replaces with a ref only when the decision is `store` with confidence in `[0.8, 1]`, the raw text is readable back, and the decision is persisted; timeouts (1.2s), low confidence, disabled gating, or archive errors keep full text. Previously sent full outputs never flip to refs on replay; persisted refs survive restarts; incremental `previous_response_id` requests skip first-view gating.
- Inspect `X-Foldport-Jev` response header: `bypass`, `inline`, `stored`, or `unconfirmed`.

#### OMP Tool Discovery, Compaction Handoff & Subagents
- Tool catalogs cache per session for 30s (falling back to cached tools on timeout/refusal and retrying after at least 5s). If another extension already registered `compress` or `search_context`, Foldport exposes `foldport_compress` and `foldport_search_context`.
- After OMP compaction succeeds, the extension captures up to 4 deduplicated Foldport summaries (`<= 384` UTF-8 bytes each) from the latest successful main request on the active branch and records them with `CompactionEntry.id` so restored sessions retain recall context (`foldport_expand` recovers originals within retention).
- In a primary OMP session, `foldport_task_checkpoint` saves the current goal, stage, evidence, next action, and pending checks in the active branch. Each OMP compaction handoff carries the checkpoint as of that compaction. `inspect` reads the current checkpoint and checks cited local paths and job status. Later `save` and `clear` calls update what `inspect` sees and take effect in the next compaction handoff.
- The same tool keeps up to 24 notes on the current branch. `remember` adds or corrects up to six notes by key. Record constraints, `open` issues, decisions, rejected alternatives or a `milestone` with evidence. `recall` lists the index, reads up to six `keys`, or accepts a natural-language `query` of up to 512 characters. A query searches locally and can use Jev when `memory_recall` is enabled. `forget` withdraws notes and keeps the underlying journal. Task `clear` preserves notes. OMP `/clear` and new sessions start with none.
- Use the exact `fp_` reference in `evidence` to connect a note to its source. `open` and `constraint` protect cited evidence and take precedence over `consumed`. For example, after reviewing a successful test log, mark its ref `consumed` to replay a shorter pointer on older turns. The original remains retrievable. A consumed fold can also leave the compact handoff. Change or withdraw the marker to restore ordinary replay.
- With the default recall settings, the next compaction carries up to 3,072 UTF-8 bytes of note data. Constraints must fit or the write fails atomically. Exact keys requested by the user, open issues and recent notes follow in that order. Omitted keys stay available for `recall`.
- The main OMP session supplies note categories and exact refs to guide foreground and background summaries. The gateway uses fixed instructions and keeps this metadata out of upstream headers. Ordinary messages, tool arguments and compact handoffs can still include note text. Changes to branch memory invalidate old compression prompts and pending background results.
- Automatic notes are historical observations. A short, explicit user choice or rejection, a successful verified checkpoint, or an evidenced `todo done` with a confirmed task transition can qualify directly. For text-only checklists the title or ticket must exactly match a checked row. These receipts document reported work and do not independently verify tests. An assistant conclusion or a confirmed summary requires matching statements on two separate user turns. The first observation keeps a digest and source identifiers. Matching normalizes labels, whitespace and punctuation and does not infer paraphrases.
- When enabled, a background summary can also identify a stable subject and selected value, or a rejected alternative. The gateway checks exact quotes against the original assistant text. It returns only source positions, fingerprints and references for newly committed folds. The client verifies them against the current request and learns `via: semantic` only after a successful turn with matching evidence from two distinct archive refs and source turns. Replaying a fold cannot corroborate itself. The note retains an original sentence. Unmatched suggestions are discarded. Invalid structured summaries leave the original history in place.
- `recall` shows `via` on learned notes. Cite its key in `forget` to suppress relearning on this branch, or `remember` the same key to make the correction explicit. Manual notes take priority. At most six of the 24 active slots are automatic. Automatic notes expire after 30 days, while the journal and explicit notes remain. Only explicit writes can mark a constraint, an open issue or a consumed ref.
- `search_context` searches folded summaries first, adds archived tool outputs when first-view gating is active, and applies `search_rerank` per profile.
- Main sessions and in-process subagents each resolve ID, profile, and tools from their originating session; subagents inheriting the provider without the session extension still proxy requests but skip per-session archiving, folding, and metrics.
- For standalone binary OMP builds with a custom entry importing `clients/omp/foldport.mjs`, bundle first:
  ```sh
  bun build ./entry.mjs --target bun --format esm \
    --external '@oh-my-pi/pi-ai' --external '@oh-my-pi/pi-catalog/build' \
    --outfile ./foldport-session.mjs
  ```

#### Independent Advisor Sessions (OMP 19.4.1)
- Apply [clients/omp/omp-19.4.1-advisor.patch](clients/omp/omp-19.4.1-advisor.patch):
  ```sh
  git -C /path/to/oh-my-pi apply "$PWD/clients/omp/omp-19.4.1-advisor.patch"
  ```
- Selecting a `foldport/…` model for an Advisor gives each Advisor its own Foldport session, summaries, and archive namespace isolated from the main session and peer Advisors.
- Configure `advisor_profile` (default `migrated`) and `advisor_context_budget_tokens` (default `128000`, bounding both Foldport's fold trigger and OMP's local compaction threshold without altering the true model window) in `FOLDPORT_CLIENT_CONFIG`. Branch switches, resets, or restarts that rebuild Advisor context start a fresh archive generation.

#### Importing an OMP Conversation from Bili
```sh
# 1. Bind the target OMP session ID to the migrated profile on the running Foldport
curl --fail -sS http://127.0.0.1:18643/mcp \
  -H 'Content-Type: application/json' \
  -H "X-Foldport-Session: $PI_SESSION_ID" \
  -H 'X-Foldport-Profile: migrated' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'

# 2. Import a consistent snapshot from Bili unified SQLite in a single transaction
go run ./cmd/foldport-import-bili \
  --source "$HOME/.local/share/billion-context/sessions/index.db" \
  --state .state --conversation "$PI_SESSION_ID"
```
- Preserves verifiable `mNNNNN` refs, `bN` summaries, `bN:full` raw text, `bili:message:<seq>` records, and available image bytes (base64). Safe to re-run while Bili is still active (rolls back cleanly on local conflicts or name collisions); refuses potentially stale projections for egress-ledger-authoritative sessions.
- Switch to the Foldport provider inside OMP after import (`clients/omp/foldport.mjs` also exports `registerFoldport(pi, {profile, modelId, baseUrl})` for session-level registration in running OMP processes).

</details>

---

## Current Scope & References

- **Verified**: Folding and in-place expansion on live Responses requests, structured tool excerpts, per-session paginated retrieval, post-restart search, and controlled Jev keep/replace branching (`X-Foldport-Jev`).
- **Known Gaps**: Context rewriting covers **OpenAI Responses** (SSE streams are proxied directly); multi-level recursive compaction, Headroom image compression, and other upstream protocols are not yet covered; multi-week continuous soak data is still being gathered.
- **Pinned Reference Catalogs**:
  - [Bili Context capability catalog](docs/bili-context.md)
  - [Headroom capability catalog](docs/headroom.md)
  - [Upstream adoption TODO](docs/upstream-todo.md)
