# Architecture

> **agent = model + harness.** The model is stateless. The harness turns it
> into an agent: it gives it tools, it remembers state, it enforces permissions,
> it recovers from errors, and it checks the model's work.

```
            ┌──────────── harness CLI / any HTTP client ────────────┐
            │   SSO login · sessions · chat · approvals · SSE        │
            └───────────────────────┬───────────────────────────────┘
                                    │ HTTPS + Bearer token
┌───────────────────────────────────▼──────────────────────────────────────┐
│ harness-server (stateless; run N replicas behind a load balancer)         │
│                                                                          │
│  middleware: recover · security headers · body limit · request log       │
│              authn (token → principal) · RBAC permission · rate limit    │
│                                                                          │
│  ┌──────────── agent.Runner (one per run, holds session lease) ───────┐  │
│  │ load history → repair → compact if needed → model.Complete         │  │
│  │      ↑                                         │                    │  │
│  │      │                 tool_use? ── no ──▶ verify cmds ── pass ──▶ done
│  │      │                     │ yes                 │ fail             │  │
│  │      │       policy.Decide (allow/ask/deny)      └─ feed back ──┐   │  │
│  │      │             │ask → approval (DB) ← human via API         │   │  │
│  │      └── tool results ◀── tools.Run (os.Root / sandbox) ◀───────┘   │  │
│  └────────────────────────────────────────────────────────────────────┘  │
│      │ llm.Provider                    │ sandbox.Executor                 │
└──────┼─────────────────────────────────┼──────────────────────────────────┘
       ▼                                 ▼
 Anthropic · OpenAI(-compatible:   docker run --network none --read-only
 vLLM, SGLang, llama.cpp, LM        --cap-drop ALL --user nobody ...
 Studio, LocalAI, TGI) · Ollama ·   (optionally --runtime runsc / gVisor)
 Bedrock · Vertex (Gemini/Claude) ·
 LangChain bridge → anything else
                    Shared state: SQLite | Postgres | MySQL
```

## Packages

| Package | Responsibility |
|---|---|
| `internal/llm` | Provider-neutral message/tool types, the `Provider` and `Streamer` interfaces, retry with backoff and jitter, and bounded HTTP and SSE/NDJSON stream reading. |
| `internal/llm/{anthropic,openai,ollama,bedrock,vertex,langchain}` | Wire-format adapters. Bedrock does its own SigV4 signing, checked against AWS's test vector. Vertex uses Google ADC. |
| `internal/llm/registry` | Builds providers from config (including the local-server presets, which use the OpenAI-compatible adapter), resolves model aliases plus per-role model access, and lists provider models for admins. |
| `internal/agent` | The loop: compaction and summarization, history repair, approval waits, the verification loop, budgets, leases and events. |
| `internal/tools` | Tool interface, role-scoped registry, and built-ins: `read_file`, `write_file`, `edit_file`, `list_dir`, `search_files`, `bash`, `update_plan`, `read_tool_output`, `http_fetch`. |
| `internal/mcp` | MCP client: connects to admin-configured servers (streamable HTTP, or stdio inside a hardened container) and exposes their tools as `mcp__<server>__<tool>`. |
| `internal/egress` | Sandbox egress proxy (`sandbox.network: proxy`): signed per-command grants, host/port allowlist checks, public-address-only dialing, audit; plus the `egress-relay` TCP forwarder. |
| `internal/sandbox` | Command execution: hardened Docker, Kubernetes pods, Firecracker microVMs, local (dev only), or disabled. |
| `internal/archive` | Confined tar packing and extraction for workspaces (uploads, downloads, Firecracker transfers): no `..`, absolute paths, links or special files; size and entry limits. |
| `internal/sandbox/fcproto` | Host↔guest protocol for Firecracker (framed JSON + tar over vsock), and the guest's egress relay (`Forward`). |
| `cmd/fc-agent` | Guest init for the Firecracker rootfs: runs one command (relaying its proxy connections over vsock with `network: proxy`) and powers off. |
| `internal/policy` | Ordered allow/ask/deny rules scoped by tool, argument regex and role. |
| `internal/auth` | RBAC, API keys and login sessions (hashed opaque tokens, with the time and method of their MFA), OIDC SSO (Okta, Entra, Google, any compliant IdP; reads `amr`/`acr`/`auth_time`), TOTP and recovery codes, and passkeys (WebAuthn). |
| `internal/store` | Portable SQL persistence and migrations, users, tokens, sessions, messages, events, approvals, usage, and the audit log with its HMAC chain, stream cursors and job leases; consistent snapshots and portable row import for backups. |
| `internal/auditstream` | Delivers audit entries to the configured streams (HTTPS webhook in JSON, NDJSON or Splunk HEC; syslog over TLS; JSON-lines file; stdout) from a leased cursor per stream, in order and at least once, with backoff. |
| `internal/backup` | Encrypted backups: database rows, library, baselines and optional workspaces as a tar.gz sealed with the backup key, to a directory or S3 (its own SigV4 signer and multipart uploads); retention, scheduling with a job lease, and restore into a new database of any driver. |
| `internal/seal` | AES-256-GCM encryption at rest with key ids for rotation; values are bound to their table, column and row (or session and path); large files are sealed as chunked streams. Used by `store`, `changes` and the library when `encryption.key_env` is set. |
| `internal/ratelimit` | Per-IP and per-user token buckets and a per-user concurrent-run cap; memory, Redis (Lua, shared) or database backends. |
| `internal/chat` | The Chat harness: a message tree with versions, the answer runner (streaming, stop, run leases, context fitting, attachments resent within a budget), linked pages read for every model ("sources"), document text planned into the context window, web search (the `web_search` tool, or an automatic search decision and result pages for models without tools), the vision describer (pictures and scanned PDF pages read by a vision model for models that can't, pages rendered with pdftoppm), the `web_fetch` and memory tools for models that call tools, skills (listed in the prompt, loaded by tool models, given with `/name` or picked by one short call for models without tools), the SSRF-safe page fetcher and the chat system prompt. |
| `internal/skills` | Skills: SKILL.md parsing and checks, zip import and GitHub archive discovery (Claude Code plugin layout or any folder of skills) read in memory with size, entry and path limits, the download at a pinned commit, the per-user catalog (own skills, then shared ones), the `use_skill`, `read_skill_file` and `run_skill_script` tool definitions shared by Chat and coding sessions, and script runs in the sandbox without network. |
| `internal/chat/research.go` | Deep research: the plan answer, then searches, page and file reading, notes per source, follow-up rounds and the report with checked citations, saved as an artifact. |
| `internal/chat/assistant.go` | Chat assistants in answers: the assistant's live knowledge files merged with the project's (`loadKnowledge`, embedded as `assistant_file` items under the owner), the skill catalog and MCP tool filters. The API (`internal/server/assistants.go`) handles drafts, co-editors, team and organization sharing and the hash-checked approval. |
| `internal/chat/code.go` | Code execution in Chat: run workspaces, copying the chat's files in, finding and keeping the files a run wrote, the `run_code` tool and Analyze for models without tools. |
| `internal/imagegen` | Text-to-image clients: the OpenAI Images API (OpenAI and compatible local servers), Stable Diffusion WebUI, ComfyUI (an admin workflow with placeholders, queued and polled), Bedrock (Titan Image, Nova Canvas, Stability) and Vertex Imagen. Base64 answers only, size caps, PNG/JPEG/WebP checks, no redirects, errors without provider bodies. |
| `internal/voice` | Speech-to-text and text-to-speech clients for OpenAI-compatible `/audio/transcriptions` and `/audio/speech` (OpenAI, LocalAI, vLLM, Speaches, Kokoro): multipart uploads from memory, no redirects, size-capped answers, audio signature checks, errors without provider bodies. |
| `internal/websearch` | Clients for SearXNG, the Brave Search API and Tavily: only the configured endpoint, no redirects, size-capped answers, results reduced to plain text and http(s) URLs. |
| `internal/docs` | Reads documents attached in Chat (PDF, Word, Excel and PowerPoint including the 97-2003 formats through a bounded compound-file reader, OpenDocument, RTF, EPUB, .eml and Outlook .msg, HTML, text) into text with bounded sizes, optionally converting 97-2003 files with headless LibreOffice, and ranks passages against a question (BM25) for documents too long for the context window. Ported from lounge-mcp-server. |
| `internal/server` | HTTP API, SSE streaming, workspace file transfer, projects, library, search, schedules, session-rail endpoints, admin endpoints, and the embedded web UI (`ui/`, cookie sessions with CSRF protection) with its help (`ui/help.json`). |
| `internal/changes` | Per-session change tracking: a bounded baseline snapshot outside the workspace, summaries with line counts, and line diffs. |
| `internal/mail` | Notification email: fixed plain-text messages with links, an SMTP client that requires TLS, and the dispatcher that sends from the database outbox with leases, relevance checks and retries. |
| `internal/schedule` | Cron parsing (5 fields, aliases, time zones and DST) and the scheduler loop that claims and launches due runs. |
| `bridges/langchain` | Python sidecar that exposes any LangChain chat model over the neutral protocol. |

## How each harness concern is handled

**Tools and execution.** Tools are typed by JSON Schema and inputs are decoded
strictly (unknown fields are rejected). File tools go through `os.Root`, which
blocks `..`, absolute paths and symlink escapes at the syscall level. `bash`
runs only through a `sandbox.Executor` (Docker, Kubernetes or Firecracker).
With `sandbox.network: proxy` each command gets a signed grant in its
`HTTP(S)_PROXY` URL; the egress proxy in the server checks every connection
against the admin host list and the project's narrowing. Docker and
Kubernetes sandboxes reach it over an isolated network; Firecracker VMs,
which have no network device, through a guest relay over vsock to a per-VM
host socket.
Output is capped, and timeouts kill the container, pod or VM rather than just
the client process. MCP servers add tools at startup (a server that is down then
is retried in the background and adds its tools when it connects); they are
filtered by role per run and always pass through the same policy and
approval path.

**Context management.**
* *Persistence:* every message and event is written to the DB as it happens, so
  a session can be resumed from any replica, after a crash, or days later.
* *Compaction:* before each model call the harness estimates the context size.
  Above `compaction_ratio × context_window`, older messages are summarized by
  the same model into a rolling `<conversation_summary>` and marked
  `compacted`. They're kept for audit but no longer sent. The cut point is
  always a plain user message, so a tool_use/tool_result pair is never split.
  A session may set a lower point of its own (`config.compact_at`, from 0.3
  up to the server's ratio), and `POST /v1/sessions/{id}/compact` summarizes
  on request under the session lease.
* *Images:* `generate_image` (offered to tool models when the user's role
  and the chat's model locality allow) and the Image button
  (`Request.Image`, which skips the chat model) both call
  `Runner.generateImages`: guard, budget, one of 4 server slots, the
  `imagegen` client, then each picture is stored with
  `AddGeneratedChatAttachment` (sealed, bound to the answer) and announced
  with an `attachments` event. Later prompts get a note instead of the
  pictures. Usage is recorded under model `images`, source `chat`.
* *Code:* `run_code` (offered to tool models when `chat.code` is on and the
  user's role allows) and Analyze (`Request.Analyze`) both call
  `Runner.runCode`: one of `max_concurrent` slots, a fresh workspace under
  `sandbox.workspace_root/.code-runs` with the chat's files on the answer's
  branch, the code in `.harness/run.py`, one `Exec` on the code sandbox
  (`Config.CodeSandbox`: the sandbox with the code image and no network),
  then new or changed files are stored with `AddGeneratedChatAttachment` (or
  replaced, when a later run in the answer rewrote them) and announced with
  an `attachments` event. For models without tools, Analyze turns the first
  Python block of an answer into a `run_code` call (`analyzeCall`) and sends
  calls and results to the model as text (`textTurn`).
* *Research:* `Request.Research` makes the answer a plan (`researchPlan`:
  one completion parsed into `PlanStep`s, kept in `Stored.Research`).
  `POST /v1/chats/{id}/research` starts it with the user's edits
  (`Request.ResearchRun`): `Answer` reuses the plan's message and the
  depth's timeout, and `researchRun` takes one of `max_concurrent` slots,
  takes notes on the chat's and project's files (ranked with the project
  index), then per round runs searches, picks unread results (at most 3 per
  host) and reads and notes them `parallel` at a time, asking for follow-up
  searches between rounds. `write` streams the report from the numbered
  notes, `cleanReport` checks citations and links, and the report is saved
  with `artifactSet.create`; progress goes out as `research` events and is
  saved with the message.
* *Assistants:* a chat may carry `assistant_id`, set when it is created.
  Before each answer, compaction or context estimate the server loads the
  assistant and checks the user can still use it (`answerSetup`), applies a
  fixed model and refuses hidden modes, then passes it as
  `Request.Assistant`. `prepare` adds a "## Assistant" section (instructions
  in `<assistant_instructions>`) to the prompt, merges the assistant's live
  files with the project's in one "## Knowledge files" section and project
  index, wraps the skill catalog when only some skills are allowed and drops
  MCP tools it doesn't allow (also refused at call time). Organization
  assistants keep changes in `assistants.draft` and file `state`
  (`added`/`removed`) until an administrator approves the hash of the
  reviewed version (`AssistantReviewHash`).
* *Voice:* the browser records with MediaRecorder (silence detection for
  hands-free) and posts the audio to `/v1/voice/transcriptions`, which checks
  role, model locality and budgets, holds the audio in memory for the one
  provider call and returns text to the message box. Read-aloud strips
  Markdown in the browser and posts parts of at most `max_chars` to
  `/v1/voice/speech` (guard applied), or uses on-device voices. Usage is
  recorded under source `voice`.
* *Chat compaction:* the chat runner estimates each request the same way.
  Above the chat's point, all but the last two exchanges of the branch are
  summarized by the chat's model (with the previous summary) into a row of
  `chat_summaries` (sealed), keyed by the last message it covers. A branch
  that contains that message is sent the summary instead of the messages
  before it; a branch that doesn't (an earlier message was edited) is sent in
  full. If summarizing fails the oldest exchanges are dropped instead.
  `POST /v1/chats/{id}/compact` does the same on request under the chat's run
  lease, and `GET /v1/chats/{id}/context` estimates the branch shown.
* *Repair:* if a run is interrupted between a tool call and its result, the
  next load injects synthetic error results. Every provider rejects dangling
  tool_use blocks, so without this the session would be stuck.
* *Truncation:* tool outputs are capped per call (`max_tool_output_bytes`),
  keeping the start and the end.
* *Shortening:* each request sends older tool output (from before the last
  `tool_output_history.keep_turns` model turns, longer than `min_bytes`) as
  a 400-byte head and tail with the tool call id. The model calls
  `read_tool_output` with the id, and optionally a line range, to read the
  stored output again; it looks only in the running session's messages. The
  cut-off moves in steps of `keep_turns` turns, so the prompt prefix stays
  the same between steps and provider prompt caches keep matching. Only the
  request changes: stored messages, the transcript and compaction see the
  full output. It is skipped when the model can't call `read_tool_output`.

**Streaming.** Providers that implement `llm.Streamer` deliver text deltas
while the model generates. The runner coalesces them (up to 2 KiB, or every
150 ms) into `assistant_delta` events, which go through the same event log
and SSE path as everything else, so a client on any replica sees them. Once
the model call ends, the deltas for that call are compacted to one empty
`stream_compacted` marker: they exist only for live display. The marker keeps
the newest sequence number, so later events never reuse a number a live
client has already seen. If a stream fails partway and the
retry starts over, a `reset` delta tells clients to discard what they showed.

**Prompt caching.** Off by default; with `prompt_cache: true` on a model,
Anthropic and Vertex Claude requests mark three
cache breakpoints: the last tool definition, the system prompt and the final
message. Each agent step reuses the previous step's prefix. Bedrock gets the
equivalent `cachePoint` blocks when enabled. Usage is normalized so that
`input_tokens` is always the whole prompt, with `cache_read_tokens` and
`cache_write_tokens` reported separately.

**Workspace files.** Each session's workspace can be listed, downloaded
(single files, or a directory as `.tar.gz`) and uploaded through the API.
Writes take the session lease for their duration, so a run can't start while
files are changing, and are refused while a run or an approval is pending.

**Projects, memory and instructions.** The system prompt is assembled from
the base prompt, the project's instructions, the project's memory (framed as
notes that may be out of date) and the session's own instructions. Projects
also supply defaults for new sessions (model, verify commands, auto-approved
tools) and can turn tools off; a session can turn off more. Turned-off tools
are not sent to the model and are refused if called. Memory is edited only by
users. `GET /v1/sessions/{id}/context` estimates how the context window is
used per category.

**Change tracking.** Before the first tool call of a run, the runner makes
sure the session has a baseline: a manifest (size, mtime, SHA-256) plus
copies of small text files, kept in `<workspace_root>/.baselines/<id>`.
Uploads and library copies are folded into the baseline so they don't count
as agent changes. `changes` compares the workspace with the baseline;
`changes/diff` returns hunks from a bounded LCS line diff; `changes/reset`
takes a new baseline ("mark as reviewed").

**Scheduled runs.** Every replica polls for due schedules
(`scheduler.poll_interval`). A replica claims one by compare-and-swap on
`next_run_at`, so each due time fires once, then starts the run as the
owner, either in a new session (optionally in a project) or as a message in
an existing session. Runs are unattended: approvals are denied unless the
schedule says to wait.

**Web UI.** Plain ES modules (`lib.js` helpers, `shell.js` layout and
router, `views/*.js` pages), no build step. The layout is a left sidebar
(customizable menu and Recents), the main area and, in sessions, one
right-hand panel at a time: the Activity panel (Environment, Context,
Changes, Outputs) or the Side panel (the plan), or none. User preferences are
stored server-side. `ui/help.json` holds the user and admin help; tests fail
if a route, config key, CLI command or sidebar item isn't documented there.

**Plans, queue and sharing.** `update_plan` is a built-in, side-effect-free
tool; the runner validates its input and emits a `plan_updated` event, and
`GET /v1/sessions/{id}/plan` returns the latest one. Follow-up messages queue
in `queued_messages`. When a turn finishes cleanly, the replica that ran it
pops the oldest message (a single-row DELETE decides the winner) and starts
it as the owner; if the run can't start, the message goes back in its place.
A failed or stopped turn leaves the queue paused. `session_shares` grants
read-only access; every read handler goes through one access check that
returns owner, admin or shared, and every write handler still requires
ownership (or `session:admin:all`).

**Reasoning effort.** A model lists its allowed levels in `efforts`; config
validation checks them against what the provider type's adapter can send.
The session stores its pick in `config.effort`, the API accepts only one of
the model's levels, and the runner resolves the value again on every call
(`registry.Model.Effort`): a pick the model doesn't offer falls back to the
model's `default_effort`, so a stale or edited value never reaches a
provider. Adapters put it in `output_config.effort` (Claude),
`reasoning_effort` (OpenAI-compatible, Gemini) or `think` (Ollama).

**Reasoning replay.** The Claude adapters keep `thinking` and
`redacted_thinking` blocks as opaque `reasoning` blocks holding the exact JSON
received (streamed deltas are folded into the block), and send them back
unchanged in the assistant turn. Their signatures bind them to the request
prefix, so the runner tags each with a fingerprint of the provider, system
prompt, tool set (as a sorted set) and compaction summary, and replays only
the newest run that matches the current fingerprint: stale blocks are dropped
as a leading run, which Claude accepts, never from the middle. Keep-tail
compaction and edited instructions, memory or tools therefore don't send
invalid blocks. The Bedrock adapter does the same with Converse
`reasoningContent` values, keeping only signed or redacted reasoning
(Claude's); unsigned reasoning from other model families isn't sent back.
As a safety net, a 400 rejecting a replayed reasoning block is retried once
with all reasoning removed. Each block records its format, so it only goes
back to the API that produced it; other adapters ignore it, and the message
API and event stream omit it.

**Guardrails.** RBAC (admin, operator, viewer) gates every endpoint. Policy
rules gate every tool call. `ask` creates a durable approval that any replica
can decide, with a timeout that counts as a denial. Rate limits apply per IP
and per user, with a concurrent-run cap and a daily token budget. Every model
alias can be restricted by role.

**Self-verification.** A session can declare `verify_commands`. When the
model says it's done, the harness runs them in the sandbox. On failure, the
output goes back to the model with instructions to fix it, up to
`max_verify_attempts` times. The model can't declare success; the harness
decides.

**Error handling.** Provider errors are classified (429, 5xx and transport
errors are retryable) and retried with exponential backoff, full jitter and
`Retry-After`. A tool error comes back to the model as an `is_error` result
instead of crashing the run. A `max_tokens` stop makes the model continue.
`max_iterations` and `run_timeout` bound runaway loops.

## Scaling

* Servers are stateless; the DB is the source of truth.
* **Session leases** (`AcquireLease` with a per-run token, heartbeat every
  TTL/4) guarantee one runner per session across all replicas. A crashed
  replica's lease expires and another replica can take over.
* SSE streams and approval waits poll the DB once a second, so a client on
  replica A sees a run executing on replica B. An in-process bus makes the
  same-replica case instant.
* Cancellation crosses replicas: the API sets status `cancelling`, and the
  runner's heartbeat sees it.
* Notification emails are queued in the database. Each replica's dispatcher
  leases due entries, so an email goes to one sender at a time; if a replica
  dies mid-send, the lease expires and another replica retries it (delivery is
  at least once).
* Workspaces must be on shared storage (an NFS or EFS volume, or a PVC with
  RWX) if runs for one session can land on different replicas. Otherwise,
  use sticky routing by session.
* Rate limits are shared across replicas with `rate_limit.backend: redis`
  (atomic Lua scripts using Redis time) or `database` (fixed windows and
  expiring run slots). `auto` picks Redis when configured, else the database
  for Postgres/MySQL. Run slots expire, so a crashed replica can't hold them.
* For sandbox throughput, use `sandbox.mode: kubernetes` (pods scheduled across
  the cluster; workspaces on an RWX PVC) or `firecracker` on KVM hosts, or
  point `DOCKER_HOST` at dedicated sandbox hosts.
