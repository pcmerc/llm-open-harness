# llm-open-harness

An open, multi-user **agent harness** written in Go: the infrastructure around a
language model that turns it into an agent. It manages tool use, sandboxed
execution, memory and context, durable state, permissions and approvals, error
recovery, and self-verification loops.

> agent = model + harness

It draws on ideas from Claude Code, Codex, LangChain Deep Agents and AWS
Strands, and runs as a scalable server with RBAC and SSO.

## Features

| Area | What you get |
|---|---|
| **Model backends** | Anthropic, OpenAI and any OpenAI-compatible server, Ollama, **local-server presets** (vLLM, SGLang, LM Studio, llama.cpp, LocalAI, TGI) with model discovery and a reasoning display, AWS Bedrock (Converse API, SigV4 or API key), Google Vertex AI (Gemini and Claude), plus a **LangChain bridge** for everything else. Retries use backoff and jitter, and a model can name **fallback models** that answer while its provider is down. Output **streams token by token** (Anthropic, OpenAI-compatible, Vertex, Ollama), and **prompt caching** can be turned on per model for Claude on Anthropic, Vertex and Bedrock (off by default). |
| **Tools** | `read_file`, `write_file`, `edit_file`, `list_dir`, `search_files`, `bash`, `update_plan` (the agent's step checklist, shown live), `read_tool_output` (reads back shortened earlier output), the skill tools (`use_skill`, `read_skill_file`, `run_skill_script`) and `http_fetch` (host allowlist + SSRF-safe). Inputs are decoded strictly against JSON Schema. |
| **MCP** | Admin-configured Model Context Protocol servers over streamable HTTP or stdio (run in a hardened container). Tools are role-scoped, need approval by default, and their output is treated as untrusted. |
| **Sandbox** | Each command runs in a fresh, isolated environment: a **Docker** container, a **Kubernetes** pod, or a **Firecracker** microVM. No network, read-only rootfs, all capabilities dropped, non-root, resource-limited. gVisor is optional. |
| **Context** | Durable sessions in a DB, automatic **compaction** that summarizes history before the context window fills (in Code and Chat, with a lower per-session or per-chat point and **Compact now**), history repair after crashes, per-tool output caps, and older tool output sent as a short preview the model can read back in full (`read_tool_output`) to save input tokens. |
| **Guardrails** | Policy rules (allow/ask/deny by tool, argument and role), **human approval gates**, per-IP and per-user rate limits shared across replicas (Redis or database; requests are rejected with 503 while that backend is down unless `rate_limit.fail_closed: false`), a concurrent-run cap, daily token budgets, **monthly spending budgets** per team (or per person), and model access by role. |
| **Sensitive-data guard** | On by default for every model, cloud or local: secrets (cloud and API keys, tokens, private keys, JWTs, passwords) and your own patterns (regex or keywords) are found in everything sent to a model and masked with placeholders, refused, or sent after the user confirms, per category, with per-team overrides. In coding sessions, files the agent writes can get the real values back inside the sandbox. |
| **Workspace files** | List, download and upload files in a session's workspace (single files or the whole tree as `.tar.gz`) from the API, CLI and web UI. Path-confined, size-capped, audited, and refused while a run is active. |
| **Attachments and web search in Code** | Files attached with the paper clip are saved in the workspace and given to the agent with the message: a document's text (PDF, Office, OpenDocument, RTF, EPUB, email, text), pictures for models that see them, or a vision model's description for those that don't. With `agent.web_search: true` the agent gets a `web_search` tool for messages sent with **Search** on (off by default, since queries leave the server even when the sandbox has no network). |
| **Usage and metrics** | Tokens are counted per user, day, model and Chat/Code. **Admin → Usage** (and `harness usage`) shows them by user, model, day or source, with CSV export and estimated costs from per-model prices. Optional Prometheus metrics (requests, latency, model tokens, tool calls, runs, rate limiting, email, audit streams, backups) on a separate address, with no user data in them. |
| **Teams** | Administrators group users into teams, by hand or linked to an SSO group so members follow sign-ins (or SCIM). People share chats, sessions and chat projects read-only with their teams; administrators give skills to teams. |
| **SCIM provisioning** | Optional SCIM 2.0 at `/scim/v2`: Entra ID, Okta and other identity providers create, update, disable and delete accounts and keep teams in step with their groups; group-to-role mapping optional. |
| **Subagents** | The agent hands self-contained tasks to helper agents with `run_subagent`: read-only **explore** subagents run several at once, **general** ones use all tools one at a time, and projects (or admins) define their own with instructions, tools and a model, e.g. a cheap local model for searching. Each subagent's tool calls follow the same policy and approvals and show nested in the transcript. |
| **Git repositories** | Optional: a Code session starts from a GitHub or GitLab repository (cloud or self-hosted), and the agent pushes a new `harness/…` branch and opens a pull or merge request, with your approval. Users connect through a GitHub App / GitLab app or a token; tokens are encrypted and used only by the server, never in the sandbox. Projects can set a default repository for their sessions and scheduled runs. |
| **Your data and retention** | Users download everything they own as one zip (**Your data** in the account menu, `harness export`). Deleting a user disables them at once and erases their data after a grace period, with **Restore** until then. Optional retention limits delete idle chats and coding sessions, old audit entries and old usage records. |
| **Web UI** | Built into the server at `/ui/` (no build step). A customizable left sidebar (New, Search, Projects, Your library, Skills, Plugins, Scheduled, Explore, Recents), an **Activity panel** (Repository, Environment, Context, Changes with diffs, Outputs) or **Side panel** (the agent's plan) on the right, read-only **session sharing**, **queued follow-up messages**, grouped tool calls with a live status line, live token streaming, approvals, light/dark themes and built-in user and admin help. Cookie sessions with CSRF protection and a strict CSP. |
| **Chat** | A second harness on the same server and models: a conversation UI (switch with the Chat / Code icons at the top of the sidebar) with Markdown answers, web search on request (SearXNG, Brave or Tavily, for every model), attachments (documents such as PDF, Word, Excel and PowerPoint, old and new, OpenDocument, RTF, EPUB, Outlook .msg and text are read for every model and cut to the best-matching passages when long; images for models that see them, or read by a configured vision model such as gemma3 for text-only models, which also reads scanned PDFs), edit and regenerate with kept versions (‹ 2/3 ›), artifacts (documents, code, SVG and Mermaid diagrams, spreadsheets and slide decks beside the chat, with versions, edits, download as Word, Excel, PowerPoint or PDF, and save; for every model), reading the web pages you link with any model, local or cloud (SSRF-safe; models with tool calling can also read pages on request, with your approval for links you didn't give), chat projects with instructions and knowledge files, and memory that every model uses (you save memories, or a model with tool calling proposes them). Chats are private to their owner, who can share one read-only with named users; Search covers your chats' titles and message text. |
| **Skills** | Reusable instructions (a `SKILL.md` with optional references, templates and scripts, the format Claude Code uses) that models load when a task calls for them, in Chat and in coding sessions, with every model: models with tool calling load them themselves, others get the one you start with `/name` or that one short extra call picks. Write or import (zip) your own, private until an administrator shares them; administrators install them from GitHub at a pinned commit. Bundled scripts run only when turned on, in the sandbox without network. |
| **Projects** | Group sessions with shared instructions, user-edited memory, a default model, verify commands, auto-approved and disabled tools. |
| **Library and search** | Private saved prompts and files you can reuse in any session; full-text search over sessions, messages, projects, the library and your own chats. |
| **Search by meaning** | Optional embeddings from any provider (OpenAI-compatible and local servers, Ollama, Bedrock Titan/Cohere, Vertex): long Chat documents and project files are cut to the passages that match by words and meaning, models with tool calling can search project files, and Search adds **Related by meaning**. Vectors are kept in the database, sealed with the encryption key; content of chats on local models stays with local embedding models; access by role. |
| **Voice** | Dictate messages in Chat and Code, have answers read aloud, and talk hands-free in Chat. Speech-to-text and text-to-speech through any OpenAI-compatible audio API (OpenAI, LocalAI, vLLM, Speaches, Kokoro); otherwise opt-in browser recognition and on-device voices. Recordings are never stored; local models' conversations stay off cloud audio models unless allowed. |
| **Image generation** | Chat makes pictures with a `generate_image` tool for tool-calling models and an **Image** button for every model. Backends: the OpenAI Images API (OpenAI and compatible local servers), Stable Diffusion WebUI, ComfyUI (your own workflow), Amazon Bedrock (Titan Image, Nova Canvas, Stability) and Vertex AI Imagen. Pictures are checked, stored sealed with the chat and counted in budgets. |
| **Deep research** | Optional: the **Research** button has the model draft a plan (questions and web searches) that the user edits and starts; the server then searches, reads many pages and the chat's files, has the model take notes and write a report with checked, numbered citations, saved as an artifact. Works with every model, local ones without tools too. |
| **Assistants** | Reusable chat setups: instructions, knowledge files (text and documents: PDF, Word, Excel, PowerPoint and more), conversation starters, a suggested or fixed model, which modes start on or are hidden, and which MCP tools and skills they get. Shared with co-editors and teams, or with the whole organization after an administrator approves the exact version. Works with every model, cloud or local. |
| **Code execution in Chat** | Optional: models run Python on the chat's files in the sandbox, with no network, to calculate, analyse spreadsheets and make charts and files. Tool-calling models get a `run_code` tool; the **Analyze** button lets every model (local ones without tools too) run the Python blocks it writes. Files runs save are kept sealed with the chat; runs can need the user's approval. |
| **Scheduled runs** | Cron schedules (with time zones) that start a session or continue one, unattended: tools that need approval are denied by default. Each due run fires once across replicas. |
| **Change tracking** | A per-session baseline shows which files the agent added, modified or deleted, with line counts and diffs, until you mark them reviewed. |
| **Self-verification** | Per-session `verify_commands` run when the model says it's done. Failures go back to the model to fix. |
| **Encryption at rest** | Optional AES-256-GCM encryption of conversations and tool output, session titles and settings, projects, the library (prompts and files), skills, schedules, audit details and change-tracking baselines (`encryption.key_env`), with key rotation and `harness-server reencrypt`. |
| **Users** | OIDC SSO (Okta, Entra ID, Google, any OIDC IdP) with group→role mapping, API keys, admin/operator/viewer roles, and an audit log. **Two-step sign-in** (`auth.mfa.mode`: off, optional by default, or required): MFA reported by your IdP, or the harness's passkeys and authenticator apps with recovery codes; admin changes and new API keys need a recent check, and API keys can be limited by role and lifetime or turned off. |
| **Audit log and streaming** | Every audit entry is numbered and chained with a keyed hash, so **Check integrity** (or `harness-server audit verify`) finds an entry that was changed, inserted or removed. Optional **audit streams** send each entry as it is written to an HTTPS webhook (JSON, NDJSON or Splunk HEC, with a signing key), syslog over TLS, a JSON-lines file or standard output: in order, at least once, resuming after outages. |
| **Backups** | Encrypted backups of the database, library, change baselines and (optionally) workspaces to a directory or any S3-compatible bucket, on a schedule or on demand, with retention. Encrypted with a separate backup key; restore with `harness-server restore` into a new database of any supported driver (SQLite, PostgreSQL, MySQL). |
| **Email notifications** | Optional SMTP (TLS required) for invitations and for approvals waiting, failed scheduled tasks and shared sessions and chats. Queued in the database, retried with backoff, capped per user, and each user picks which ones they get. Emails carry only a link, never session content. |
| **Scale** | Stateless replicas with SQLite, Postgres or MySQL. Session leases give one runner per session across the cluster, and events stream over SSE from any replica. |

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and [docs/SECURITY.md](docs/SECURITY.md).

## Demo in one command

```bash
scripts/demo.sh            # one server binary with SQLite: Chat (needs Go)
```

```bash
scripts/demo.sh --docker   # the Docker Compose quick start: sandboxes for coding sessions
```

It finds a model (Claude when `ANTHROPIC_API_KEY` is set, OpenAI when
`OPENAI_API_KEY` is set, otherwise Ollama: a local one with a model pulled,
or with `--docker` one it starts and pulls `qwen3:8b` into), makes an admin
account and prints its API key, then serves <http://localhost:8080>. Its
data, secrets and key stay in `.demo/` (owner-only); `--reset` deletes them.
`--mfa required` shows two-step sign-in, `--help` lists the options. It is
for demos: plain http on 127.0.0.1, and without `--docker` coding sessions
can't run commands.

## Quick start (local, no SSO)

```bash
make build
```

```bash
cp harness.example.yaml harness.yaml   # trim providers/models/oidc to what you use
```

```bash
make sandbox-image                      # or set sandbox.image: alpine:3.25
```

```bash
export ANTHROPIC_API_KEY=...            # whichever providers you configured
```

```bash
export HARNESS_TOKEN_PEPPER=$(openssl rand -hex 32)   # keep it: changing it invalidates all tokens
```

```bash
./bin/harness-server -config harness.yaml bootstrap -email you@example.com   # prints an admin API key
```

```bash
./bin/harness-server -config harness.yaml
```

In another terminal:

```bash
export HARNESS_SERVER=http://127.0.0.1:8080 HARNESS_TOKEN=olh_k_...
```

```bash
./bin/harness models
```

```bash
./bin/harness run -model claude -verify "go test ./..." -auto-approve bash \
  "Create a Go module with a Fibonacci function and table-driven tests"
```

The CLI streams the agent's progress and prompts `approve? [y/N]` whenever a
tool call needs approval.

Ask in Chat from the terminal (a new chat, or `-chat ID` to continue one),
with files and web search, and manage skills:

```bash
./bin/harness ask -model claude -attach report.pdf "Summarize the risks in this report"
```

```bash
git diff | ./bin/harness ask -model claude -
```

```bash
./bin/harness skills import ./my-skill            # a folder with SKILL.md, or a .zip
```

Move files in and out of a session's workspace:

```bash
./bin/harness upload SESSION_ID ./src code        # a directory goes up as tar.gz
```

```bash
./bin/harness files SESSION_ID code
```

```bash
./bin/harness download SESSION_ID code/main.go     # never overwrites a local file
```

```bash
./bin/harness download-all SESSION_ID ./result     # extracts into a new directory
```

Or open <http://127.0.0.1:8080/> in a browser and sign in with the API key (or
SSO, if configured). The key is exchanged for a browser session and isn't
stored in the browser. Two-step sign-in is optional by default: turn it on
for your account under **Security** in the account menu (passkeys need
`server.public_url`, https or `http://localhost:…`), or set
`auth.mfa.mode: required` to ask everyone, or `off` to remove it.

## Releases and container images

Each `vX.Y.Z` tag publishes a GitHub release and container images
(`vX.Y.Z-rc.N` tags are pre-releases). To release, bump `VERSION` (for
example `0.4.0`, or `0.4.0-rc.1`) in a pull request and merge it: the
`tag-release` workflow tags the merge commit and starts the release. CI
refuses a `VERSION` that goes backwards. A tag pushed by hand on a commit of
`main` releases the same way. Release archives:

| Binary | Platforms |
|---|---|
| `harness` (CLI) | Linux, macOS, Windows on amd64 and arm64 |
| `harness-server` | Linux and macOS on amd64 and arm64 |
| `fc-agent` (Firecracker guest agent) | Linux on amd64 and arm64 |

Images on GitHub Container Registry, for linux/amd64 and linux/arm64:

| Image | Use |
|---|---|
| `ghcr.io/pcmerc/llm-open-harness/server` | Server, CLI and the docker CLI, for `sandbox.mode: docker` |
| `ghcr.io/pcmerc/llm-open-harness/server-minimal` | Server and CLI on distroless (no shell), for Kubernetes, Firecracker or no sandbox |
| `ghcr.io/pcmerc/llm-open-harness/sandbox` | Default tool-execution image (`sandbox.image`) |
| `ghcr.io/pcmerc/llm-open-harness/sandbox-analysis` | Python data-analysis image for code execution in Chat (`chat.code.image`) |
| `ghcr.io/pcmerc/llm-open-harness/langchain-bridge` | The LangChain bridge; needs `BRIDGE_SECRET` (32+ characters) |

Builds are static and reproducible (`scripts/build-release.sh`). Every release
ships `SHA256SUMS` signed with Sigstore (keyless, from the release workflow), an
SPDX SBOM, and build provenance attestations for every archive; images carry
SBOM and provenance attestations, are cosign-signed by digest, and are scanned
with Trivy before they are pushed. Verify a download:

```bash
sha256sum --ignore-missing -c SHA256SUMS
```

```bash
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity https://github.com/pcmerc/llm-open-harness/.github/workflows/release.yml@refs/tags/vX.Y.Z \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
```

```bash
gh attestation verify harness_X.Y.Z_linux_amd64.tar.gz --repo pcmerc/llm-open-harness
```

Check the version of a binary with `harness version` or `harness-server -version`.

### Deploying

- **Single node:** `deploy/quickstart/` runs one server with SQLite, Docker
  sandboxes behind a socket proxy that allows only container calls, and an
  optional local model: Ollama (`--profile ollama`) or llama.cpp
  (`--profile llamacpp`). It listens on 127.0.0.1:8080; see the comments in
  `compose.yaml`.
- **Several replicas:** `deploy/docker-compose.yaml` runs two replicas and
  PostgreSQL with read-only root filesystems, no capabilities,
  `no-new-privileges`, health checks, and internal networks for the database
  and the Docker API proxy.
- **Kubernetes:** apply `deploy/kubernetes/sandbox.yaml`, create the
  `harness-secrets` Secret, then `kubectl apply -k deploy/kubernetes/harness`
  (Deployment with the restricted Pod Security profile, Service,
  NetworkPolicies, PodDisruptionBudget; sandboxes run as pods).

With Docker sandboxes, bind-mount the workspace folder at the same absolute
path inside the server container as on the host and set
`sandbox.workspace_root` to it: the server passes that path to Docker. Pull the
sandbox image yourself; the socket proxy doesn't allow image pulls.

## Web UI

The UI lives at `/ui/`. The **left sidebar** holds New, Search, Projects, Your
library, Plugins, Scheduled and Explore; **Edit menu** hides or reorders them.
Below the menu, **Recents** lists your sessions (each with a ⋯ menu to rename
or delete) and **Shared with you** lists sessions others shared with you.

At the top right of a session are **Share**, **Activity panel** and **Show side
panel**. The right side shows one panel at a time:

- **Activity panel**
  - **Environment**: where commands run (sandbox type, isolation, limits), the
    `/workspace` folder with a file browser, the model, editable instructions
    and project memory, and per-session tool switches.
  - **Context**: how full the context window is, with a per-category breakdown.
- **Context button** (next to the model and effort picker, in Code and in
  Chat): the percentage of the context window used; click it for a stacked
  bar by category, the room reserved for the answer and the free space,
  expandable lists of tools, MCP tools, skills, memories and project files
  (names and sizes only), how many tokens remain before auto-compact, the
  auto-compact point (the server's `agent.compaction_ratio`, or a lower one
  down to 30% for this session or chat) and **Compact now**, which summarizes
  older messages with the same model. In Chat the summary is sent instead of
  the older messages of that branch; the chat still shows them, and editing
  one starts a branch without the summary.
  - **Changes**: files the agent changed, with +/− line counts and a diff view.
  - **Outputs**: tool calls of the current or last run, with status and output.
- **Side panel**: the agent's **plan**, a checklist it publishes with the
  `update_plan` tool and ticks off as it works. The plan also shows as a card
  in the transcript.

In the transcript, consecutive tool calls collapse into one line ("Ran 3
commands, read 1 file") and a status line shows what the agent is doing and
for how long. While it works, Enter **queues** a follow-up (Ctrl/⌘+Enter
queues any time); queued messages run in order after each turn. Chips under
the message box show the workspace, sandbox and project, switch the model
between turns, and set the reasoning **effort** for models that offer it.

**Share** gives other users on the server read-only access: they see the
transcript, plan, changes and outputs live, but can't send messages, approve
tools, change settings, see your instructions or download files.

**Chat and Code.** The top of the sidebar shows which harness you're in and
two icons to switch: the speech bubble opens **Chat**, the **</>** icon opens
**Code** (Ctrl+Shift+1 / Ctrl+Shift+2). Each keeps your place. In Chat the
sidebar holds New chat, Chats, Projects (chat projects, separate from coding
projects), Artifacts and Memory, with recent chats below. Answers are rendered from
Markdown by building DOM nodes (no HTML from the model is ever parsed), images
in answers are shown as links and never loaded, and links open with
`noopener noreferrer`. The `chat:` config section sets limits or turns chat,
web reading, memory or artifacts off.

**Artifacts.** Documents (Markdown), code, SVG images, Mermaid diagrams,
spreadsheets and slide decks a model writes open in a pane beside the chat, with every version, a line diff,
your own edits, copy, download and **Save to** your library or a chat project.
Models with tool calling use `create_artifact` and `update_artifact` (edits
replace exact passages); other models write a marked block (four backticks,
`artifact type="markdown" title="…"`) that the server turns into an artifact,
so it works with local models too. Versions follow the chat's branches.
Nothing in an artifact runs: SVG is shown only as an image, Mermaid (vendored
and checksum-pinned) draws in a sandboxed, network-less frame whose SVG is
again shown as an image, and downloads of SVG are cleaned. Readers of a
shared chat see its artifacts read-only; **Artifacts** in the sidebar lists
yours from every chat.

Documents download as **Word** (.docx) or **PDF**, spreadsheets as **Excel**
(.xlsx) or CSV, and slide decks as **PowerPoint** (.pptx, with speaker notes)
or PDF; the same formats can be saved to your library. The files are written
by the server in pure Go (no LibreOffice or other program): no macros, links
only for http, https and mailto, spreadsheet formulas limited to calculation
functions, and CSV text that looks like a formula guarded with `'`. PDFs use
the built-in Helvetica and Courier fonts; set `chat.artifacts.pdf_font` to a
TrueType font (such as Noto Sans) to show Greek, Cyrillic, CJK and other
characters they lack.

Hide the left sidebar with its button or Ctrl+B; toggle the panels with their
buttons, the ⋯ menu (**View options**), Ctrl+. (Activity) or Ctrl+Shift+.
(Side). Preferences are stored on the server per user. Full user and admin
documentation is built in under **Help** and **Admin help** in the account
menu.

## Sandboxes

`sandbox.mode` picks where `bash` and verify commands run:

| Mode | Isolation | Notes |
|---|---|---|
| `docker` (default) | Container per command | Point the server at a socket proxy or rootless daemon. `runtime: runsc` adds gVisor. |
| `kubernetes` | Pod per command | Apply `deploy/kubernetes/sandbox.yaml` (restricted PSA, default-deny NetworkPolicy, scoped Role, RWX workspace PVC). The cluster's network plugin must enforce NetworkPolicy from the moment a pod starts (e.g. Calico). `runtime` sets a RuntimeClass. |
| `firecracker` | microVM per command | Needs `/dev/kvm`, a kernel and a rootfs with `cmd/fc-agent` as init. See `deploy/firecracker/README.md`. |
| `local` | None | Development only. |

`sandbox.network` controls what commands can reach: `none` (default),
`bridge` (anything; not Firecracker), or `proxy` (Docker, Kubernetes and
Firecracker): only the hosts in
`sandbox.egress.allowed_hosts`, through an egress proxy built into the
server that checks each request, refuses internal addresses and audits
access. Projects can narrow the list or turn network access off. Setup:

* **Docker:** create the network with
  `docker network create --internal -o com.docker.network.bridge.inhibit_ipv4=true harness-egress`
  and run the relay container (`harness-server egress-relay -to <server>:3128`)
  on that network and one where the server's port 3128 is reachable;
  `deploy/docker-compose.yaml` does both (`--profile egress`). Set
  `sandbox.egress.proxy_address: egress-relay:3128`.
* **Kubernetes:** apply `deploy/kubernetes/sandbox-egress.yaml` and set
  `proxy_address` to the `harness-egress` Service.
* **Firecracker:** nothing to set up: VMs reach the proxy over vsock and the
  server opens no proxy port (`listen` and `proxy_address` are ignored).
  Rebuild the rootfs with the current `fc-agent`.

## Sensitive-data guard

Every request to a model, cloud or local, passes through a guard that looks
for secrets (AWS, Azure, Google, GitHub, GitLab, Slack, Stripe, OpenAI,
Anthropic and other keys and tokens, private keys, JWTs, passwords in URLs
and in `password=`-style assignments) and for your own patterns:

```yaml
guard:
  secrets: mask              # off | warn | mask | block (default mask)
  restore_in_files: true     # give write_file/edit_file the real values, in the sandbox only
  patterns:
    - name: Project codenames
      keywords: [Falcon, Bluebird]
      action: block
    - name: Customer ids
      regex: 'CUST-\d{6}'    # RE2
      action: mask
```

* **mask**: the model sees `[secret 1a2b3c4d: GitHub token]`; the user is told.
* **warn**: the user is asked before typed text or uploads are sent
  (`allow_sensitive: true` in the API).
* **block**: messages, uploads and memories are refused before they are
  stored; anything else (tool output, web pages, files the agent reads) is
  withheld from the model with a note.

It covers messages, files and PDFs, tool output and tool calls, memories,
instructions and the system prompt in Chat and Code (subagents and scheduled
runs too), plus text sent to the embedding model. Pictures can't be checked.
Administrators override any category per team (**Admin → Teams → Manage**);
users see their policy under **Your data**. Stored chats and sessions keep
what people wrote: the guard decides what models see.

## Encryption at rest

Set `encryption.key_env` to the name of an environment variable holding a
32-byte key (`openssl rand -hex 32`). Messages, tool output, events,
approvals, queued messages, compaction summaries (Code and Chat), session titles and
settings, projects, library prompts and files, schedules, audit details and
change-tracking baselines are then stored encrypted (AES-256-GCM), each
bound to its row or path.
Existing plaintext stays readable. To rotate, list the old variable under
`previous_key_envs`, set the new key, stop the servers and run:

```bash
./bin/harness-server -config harness.yaml reencrypt
```

Afterwards, vacuum the database: old values can linger in free pages and in
earlier backups. Workspace files, user emails and names, and structural
fields (ids, models, timestamps) are not encrypted: keep the workspace volume
and the database on encrypted storage too. With encryption on, search covers
each user's newest 2,000 sessions, messages, projects and library items. See [docs/SECURITY.md](docs/SECURITY.md#encryption-at-rest).

## Email notifications

Set `mail.smtp_host`, `mail.from` and an https `server.public_url` to send
emails. With `mail.username`, put the SMTP password in the environment
variable named by `mail.password_env`.

```yaml
mail:
  smtp_host: smtp.example.com
  tls: starttls            # or tls (port 465); none only for a loopback relay
  username: harness@example.com
  password_env: SMTP_PASSWORD
  from: "LLM Open Harness <harness@example.com>"
```

Admins can email an invitation when adding a user, check the settings and
queue under **Admin → Email**, and send themselves a test email. Users choose
under **Notifications** (account menu) whether to be emailed when a tool call
waits for their approval, a scheduled task fails, or someone shares a session
or a chat with them. Emails say only what happened and link back to the server. See
[docs/SECURITY.md](docs/SECURITY.md#email-notifications).

## Usage and metrics

Every model request in Chat and Code is counted per user, day (UTC), model and
where it was spent. **Admin → Usage** shows the totals by user, model, day or
Chat/Code over a range of days, and downloads them as CSV; `harness usage`
prints the same. Give models a `price` per million tokens to see estimated
costs:

```yaml
models:
  - alias: claude
    provider: anthropic
    model: claude-sonnet-5-5
    price: {input: 3, output: 15, cache_read: 0.3, cache_write: 3.75}
usage:
  currency: USD
```

### Monthly budgets

Give a team a monthly spending limit in **Admin → Teams → Manage**; its
members share it. People in no budgeted team can get a limit each with
`budgets.default_monthly`. Spending is the estimated cost at the models'
prices (unpriced models don't count). From `warn_at` people see a warning
above the message box; once a budget is used up, models can't be used until
the first of the next month (UTC). Someone in several teams is stopped when
any of them runs out.

```yaml
budgets:
  default_monthly: 50   # per person not in a budgeted team; 0 = no limit
  warn_at: 0.8
```

### Fallback models

When a model's provider is down (overloaded, rate-limited, timing out or
unreachable, after its retries) and nothing of the answer was shown yet, the
next model in its `fallbacks` that can handle the request answers instead,
and the user sees which one did. A fallback must allow every role the model
allows, and a local model falls back to a cloud model only with
`fallback_to_cloud: true`.

```yaml
models:
  - {alias: claude, provider: anthropic, model: claude-sonnet-5-5, fallbacks: [gpt, qwen-local]}
  - {alias: qwen-local, provider: local-ollama, model: "qwen3:32b", fallbacks: [claude], fallback_to_cloud: true}
```

Prometheus metrics are off by default. When on, `/metrics` is served on its
own address, never on the UI port. Any address other than loopback needs a
scrape token:

```yaml
metrics:
  enabled: true
  addr: 0.0.0.0:9090
  token_env: HARNESS_METRICS_TOKEN   # scrapers send Authorization: Bearer <token>
```

Metrics cover API requests by route, model requests, latency and tokens by
provider and model, tool calls, runs, rate-limit refusals and emails. They
never name users or include ids, prompts or paths. The full list is in the
admin help (**Usage and metrics**).

## Data export, deleting users and retention

Every user can download what they own (account and settings, chats with their
files and artifacts, chat projects, memories, coding-session transcripts, projects,
schedules, library, own skills and token usage) as a zip from **Your data** in
the account menu, with `harness export`, or from `GET /v1/me/export`.
Workspace files and content shared with them aren't included.

**Admin → Users → Delete** (`harness user-delete ID`) disables the account and
revokes its keys at once, stops its running work, and erases its data from the
database and disk after `retention.deletion_grace_days` (default 30).
**Restore** (`harness user-restore ID`) cancels it until then. Skills the user
shared with everyone pass to the deleting admin. The audit log is kept.

Nothing else is deleted automatically unless you set a limit:

```yaml
retention:
  deletion_grace_days: 30
  chat_days: 365        # chats nobody changed for a year
  session_days: 90      # idle coding sessions, with their workspaces
  audit_days: 730       # 0 keeps them; otherwise at least 30
  usage_days: 400
  interval: 1h
```

## Audit log, streaming and backups

The audit log is tamper-evident: each entry carries a number and an
HMAC-SHA256 link over its fields and the previous link, keyed from the token
pepper. **Admin → Audit log → Check integrity**, `POST /v1/admin/audit/verify`
or `harness-server audit verify` recomputes the chain and names the first
entry that was changed, inserted or removed. Retention leaves a checkpoint, so
the chain still verifies after old entries are deleted.

Audit streams copy every entry off the server as it is written. HTTPS webhook
is the default; syslog over TLS, a JSON-lines file and standard output are
also available. Delivery is in order and at least once, from a position kept
per stream, with backoff while a destination is down; retention keeps entries
a stream hasn't delivered yet.

```yaml
audit:
  streams:
    - name: siem
      url: https://siem.example.com/ingest/harness
      token_env: SIEM_TOKEN            # Authorization: Bearer ...
      secret_env: SIEM_SIGNING_KEY     # X-Harness-Signature: sha256=...
    - name: syslog
      type: syslog
      address: logs.example.com:6514   # TLS
```

Backups hold the database (as portable rows), the library, the change
baselines and, optionally, the workspaces, in one file encrypted with a
separate backup key. Data sealed with the encryption key stays sealed, so a
restore needs the backup key, the encryption key and the token pepper.

```yaml
backup:
  key_env: HARNESS_BACKUP_KEY          # openssl rand -hex 32
  dir: /mnt/backups/harness            # or s3: {bucket, prefix, region, endpoint, access_key_env, secret_key_env}
  schedule: "17 2 * * *"               # UTC; empty = on demand only
  keep_last: 14
```

```bash
harness-server -config harness.yaml backup                  # back up now
harness-server -config harness.yaml backups                 # list backups
harness-server -config harness.yaml restore -name NAME      # check a backup
harness-server -config harness.yaml restore -name NAME -yes # restore into a new, empty database
```

**Admin → Backups** shows the settings and recent runs and has **Back up
now**. See the admin help (**Backups and restore**) for the restore steps.

## Streaming and prompt caching

Model output streams to the CLI and web UI as `assistant_delta` events while
it is generated. Bedrock and the LangChain bridge fall back to one response
per call. Set `agent.disable_streaming: true` to turn streaming off.

Prompt caching marks the stable prefix of each request (tools, system prompt
and conversation so far) as cacheable, so each agent step only pays full price
for what's new. It's off by default: set `prompt_cache: true` on a model to
turn it on (`anthropic` and `vertex-claude` models, and Bedrock models that
support it, such as Claude or Nova). Cache writes cost more than ordinary
input tokens, so it pays off for longer agent runs. OpenAI and Gemini cache
automatically regardless of this setting; the harness reports cached token
counts for every provider that returns them.

Claude's reasoning (`thinking` and `redacted_thinking` blocks, or
`reasoningContent` on Bedrock) is stored with the session and sent back
unchanged on later turns, as Claude requires. The
blocks are bound to the conversation, so after a change to the system prompt,
the tool set, the provider or the compaction summary the stale ones are
dropped (oldest first). If Claude still rejects one, the request is retried
once without them. They're never shown in the UI or returned by the API.

## Local and self-hosted models

Ollama has its own provider type, and popular self-hosted servers have
presets that fill in their usual local address. Any other OpenAI-compatible
server (llamafile, Jan, KoboldCpp, LiteLLM, …) works with `type: openai` and a
`base_url`.

| Server | `type` | Default `base_url` |
|---|---|---|
| Ollama | `ollama` | `http://127.0.0.1:11434` |
| vLLM | `vllm` | `http://127.0.0.1:8000/v1` |
| SGLang | `sglang` | `http://127.0.0.1:30000/v1` |
| LM Studio | `lmstudio` | `http://127.0.0.1:1234/v1` |
| llama.cpp server | `llamacpp` | `http://127.0.0.1:8080/v1` |
| LocalAI | `localai` | `http://127.0.0.1:8080/v1` |
| Text Generation Inference | `tgi` | `http://127.0.0.1:8080/v1` |

```yaml
providers:
  - {name: local, type: ollama}
  - {name: gpu, type: vllm, base_url: "https://gpu.internal.example.com/v1", api_key_env: VLLM_API_KEY}
models:
  - {alias: qwen3, provider: local, model: "qwen3:8b", context_window: 40960}
  - {alias: gemma, provider: local, model: "gemma3:4b", tools: false}   # plain chat, no tools
```

- **Transport.** A `base_url` must be https unless it is a loopback address.
  Plain http to another host is refused unless the provider sets
  `allow_insecure_http: true` (for a trusted private network such as a Compose
  or Kubernetes service network); the server then logs a warning at startup.
  The llama.cpp, LocalAI and TGI presets default to port 8080, which is also
  the harness's default, so set `base_url` (the server refuses a `base_url`
  that points at itself).
- **Discovery.** Admin → Models lists each provider, and **List available
  models** asks it what it serves (`/models`, or `/api/tags` on Ollama), with a
  ready-to-paste `models:` snippet.
- **Tools.** The agent needs tool calling (vLLM:
  `--enable-auto-tool-choice --tool-call-parser …`; llama.cpp: `--jinja`). For
  a model without it set `tools: false`: it gets no tools and earlier tool
  calls are shown to it as text.
- **Reasoning.** Reasoning returned as `reasoning_content`/`reasoning`, as
  Ollama's `thinking`, or as a leading `<think>` block is shown in a collapsed
  **Reasoning** box (up to 64 KB). It is never sent back to a model and
  doesn't count toward the context window.
- **Compatibility.** If a server rejects `stream_options`, set
  `stream_usage: false` on the provider (streamed calls then report no token
  usage). Set `context_window` to the context the server was started with.

## Search by meaning

With an `embeddings` block the harness also finds text by what it means,
not only by its words. It is off by default and works with cloud and local
embedding models alike:

```yaml
embeddings:
  provider: local          # a providers[] entry: openai, a local preset, ollama, bedrock or vertex
  model: nomic-embed-text  # or text-embedding-3-small, amazon.titan-embed-text-v2:0, text-embedding-005, …
  query_prefix: "search_query: "        # for models trained with prefixes
  document_prefix: "search_document: "
  allowed_roles: [admin, operator]      # empty = everyone
```

- **Chat documents and project files.** A long attachment is cut to the
  passages that best match the question, ranked by BM25 and cosine
  similarity together (reciprocal rank fusion). Project files too big for
  half the model's document room are given as matching passages with each
  message instead of whole in the system prompt (this also happens without
  embeddings, by words), and models with tool calling get
  `search_project_files`.
- **Search page.** **Related by meaning** lists the user's own chats,
  sessions, projects and library items that match the query by meaning. The
  query is embedded only when the user pauses or presses Enter
  (`GET /v1/search?meaning=true`).
- **Storage and indexing.** Vectors are half-precision rows in the
  database, sealed with `encryption.key_env` when set, compared in the
  server. A background pass (one replica, every `index_interval`) embeds new
  and changed items; documents are also embedded when first asked about.
  Changing the model re-indexes; removing the block deletes the vectors.
- **Privacy.** Only roles in `allowed_roles` are indexed or embedded.
  Chats and sessions on a local model (and their attachments) are embedded
  only by a local embedding model unless `cloud_for_local: true`.
- **Cost and status.** Embedding tokens appear in Admin → Usage under the
  model `embeddings` and source Search, outside the daily budget;
  `GET /v1/admin/embeddings` shows the index.

## Voice

Users can dictate messages (the microphone in Chat and Code sessions), have
answers read aloud (the speaker under each answer) and talk with a model
hands-free in Chat: it listens, sends what was said when the user pauses,
reads the answer aloud and listens again. Both directions use the
OpenAI-compatible audio APIs, so a cloud or a local server works:

```yaml
providers:
  - {name: speech, type: localai, base_url: "http://127.0.0.1:8080/v1"}   # or type: openai with api_key_env
voice:
  transcription: {provider: speech, model: whisper-1, max_seconds: 120}    # POST /audio/transcriptions
  speech: {provider: speech, model: kokoro, voice: af_heart, format: mp3}  # POST /audio/speech
  browser_recognition: false   # opt-in fallback when there is no transcription model
```

- **Recordings** are held in memory for one request (type allowlist and
  signature check, at most `max_bytes` and 8 at once), transcribed and
  dropped: never stored or logged. The text lands in the message box to be
  checked before sending.
- **Without a server model**, users may opt in to their browser's speech
  recognition if `browser_recognition` is on (the UI warns that most
  browsers send audio to their maker), and answers are read by voices
  installed on the device; online browser voices are never used.
- **Local models.** A cloud audio model doesn't hear or read conversations
  with a local model unless its `cloud_for_local` is set, and browser
  recognition isn't offered for them.
- **Policy and cost.** Text read by the server voice passes the
  sensitive-data guard. Both routes respect token and monthly budgets and are
  counted in Admin → Usage under the models `transcription` and `speech`,
  source Voice. `allowed_roles` limits each direction. The UI allows the
  microphone (Permissions-Policy) only while voice input is on.

## Image generation

Chat makes pictures when `images` is configured: models that call tools get
a `generate_image` tool, and the **Image** button next to the model picker
sends a message straight to the image model, so every chat model (local ones
without tools too) can make pictures.

```yaml
images:
  provider: openai        # a providers[] entry: openai or a local preset, bedrock or vertex
  model: gpt-image-1      # dall-e-3, amazon.nova-canvas-v1:0, stability.sd3-5-large-v1:0, imagen-4.0-generate-001
  sizes: [1024x1024, 1536x1024, 1024x1536]
  max_images: 2
  price: {input: 5, output: 40}   # 1,000 output tokens per picture when none are reported

# Or a self-hosted server:
# images: {type: sdwebui, base_url: "http://127.0.0.1:7860", model: sdxl.safetensors, steps: 30}
# images: {type: comfyui, base_url: "http://127.0.0.1:8188", workflow: /etc/harness/workflow.json}
```

- **ComfyUI** runs a workflow you export with *Save (API)*; its text values
  use `{{prompt}}` and optionally `{{negative_prompt}}`, `{{width}}`,
  `{{height}}`, `{{seed}}`, `{{batch_size}}` and `{{model}}`. Values are
  filled into the decoded workflow, so a prompt can't change its structure.
- **Answers are checked**: only PNG, JPEG and WebP within `max_bytes` and
  8192 pixels a side are kept; image links are never fetched and redirects
  never followed. Pictures are stored as sealed chat attachments: shared,
  exported, kept and deleted with the chat.
- **Policy and cost.** Prompts pass the sensitive-data guard. A cloud image
  model isn't used for chats with a local model unless `cloud_for_local` is
  set. Requests respect token and monthly budgets and are counted in Admin →
  Usage under the model `images`, source Chat; `allowed_roles` limits who may
  use it. Errors shown to users never include the provider's response.

## Code execution in Chat

With `chat.code.enabled`, Chat runs Python for users in the sandbox:
models that call tools get a `run_code` tool, and the **Analyze** button
lets every model, local ones without tools too, write a Python code block
that the server runs, giving the model the output to continue from (up to
`max_rounds` runs per answer).

```yaml
sandbox: {mode: docker}            # or kubernetes / firecracker; local is refused
chat:
  code:
    enabled: true
    image: ghcr.io/pcmerc/llm-open-harness/sandbox-analysis:0.5.0
    memory: 1g
    timeout: 60s
    approval: never                # always: the user approves each run
```

- **Isolated**: runs use the configured sandbox with no network whatever
  `sandbox.network` says, a read-only root, no capabilities and a non-root
  user. The code goes in a file; the command line is fixed. If the code
  sandbox can't be set up, the server doesn't start.
- **Files persist**: each run gets a fresh workspace with a copy of the
  chat's files (attachments on the answer's branch and files earlier runs
  saved); regular files it adds or changes outside hidden folders are kept
  as sealed attachments of the answer, within `max_files` and
  `max_file_bytes`, and shown under it (checked PNG, JPEG and WebP as
  pictures, everything else as downloads). Links are never followed, and the
  workspace is deleted after the run.
- **The image**: `sandbox-analysis` has pandas, numpy, scipy, matplotlib,
  openpyxl, xlrd, pyarrow and tabulate, installed from a lock file with
  hashes (`sandbox/analysis/`). Runs are audited as `chat.code.run`, never
  with their code or output.

## Deep research

With `chat.research.enabled` (and `chat.web_search` set up), Chat gets a
**Research** button with three depths. The chat's model drafts a research
plan: a few questions, each with web searches. The user edits it and presses
**Start research**; the server then runs the searches, reads the top pages
and the chat's and project's files, has the model take notes on each source,
asks it for follow-up searches between rounds, and has it write a report
with numbered citations. The report is saved as a Markdown artifact (so it
downloads as Word or PDF) and the answer is its summary.

```yaml
chat:
  web_search: {provider: searxng, url: https://search.example.com}
  research:
    enabled: true
    parallel: 3                     # pages read and noted at once
    quick:    {rounds: 1, searches: 4,  pages: 6,  timeout: 5m}
    standard: {rounds: 2, searches: 10, pages: 15, timeout: 10m}
    deep:     {rounds: 3, searches: 20, pages: 30, timeout: 20m}
```

- **Any model**: the server drives every step with plain completions, so
  models without tool calling research as well as the others.
- **Checked output**: pages and files are untrusted data and the model gets
  no tools; citations of sources that weren't read are removed, links to
  anything else are unlinked and the list of sources is written by the
  server.
- **Searches leave the server as written**: a plan whose searches the
  sensitive-data policy flags is refused, and flagged follow-up searches
  aren't run. Every search and page read is audited, and each run as
  `chat.research`.
- **Cost**: one model call per source read, per extra round and for the
  report; budgets and the guard apply as to any answer.

## Assistants

Assistants (on by default with Chat; `chat.assistants.disabled` turns them
off) let people package a chat setup they repeat: instructions, knowledge
files, up to six conversation starters, a suggested model or one it always
uses, which of Search, Analyze, Image and Research start on, off or are not
offered, and which MCP tools and skills it may use. **Make assistant** on a
chat project copies its instructions and files.

```yaml
chat:
  assistants:
    create_roles: [admin, operator]   # empty = every role that can start chats
    max_per_user: 50
    max_files: 20
    max_total_bytes: 4194304          # text of an assistant's knowledge files
    max_editors: 10
```

- **Sharing**: the owner adds co-editors by email and shares with teams
  they are in. Sharing with the whole organization needs an administrator's
  approval (**Admin → Assistants**), and so does every later change, which
  waits as a draft while everyone keeps the approved version. Approval names
  a hash of the exact settings and files reviewed, so nothing changed after
  the administrator looked can go live.
- **Privacy**: private and team assistants are invisible to administrators.
  Users of an assistant read its instructions and file names; file contents
  are only for editors and reviewing administrators. Everything is sealed at
  rest and checked by the sensitive-data guard when saved.
- **Enforced on every answer**: hidden modes, the fixed model, the tool and
  skill lists, and access (a chat whose assistant is no longer shared with
  its owner is refused; a deleted assistant leaves a plain chat).
- **Usage**: owners and co-editors see counts of chats, people and messages,
  never content.

## Reasoning effort

List the levels a model accepts under `efforts` and users get an **Effort**
chip on the New page and in the composer. The pick is stored per session and
sent from the next turn: as `output_config.effort` to Claude (`anthropic`,
`vertex-claude`), `reasoning_effort` to OpenAI-compatible servers and Gemini,
and `think` to Ollama. `default_effort` sets the level used when a session
hasn't picked one. Bedrock and the LangChain bridge have no effort setting, so
config validation rejects `efforts` on them.

```yaml
models:
  - {alias: claude, provider: anthropic, model: claude-sonnet-5-5,
     efforts: [low, medium, high, xhigh, max], default_effort: high}
```

## MCP servers

Administrators add MCP servers under `mcp_servers` (see
`harness.example.yaml`). Their tools appear as `mcp__<server>__<tool>`, can be
restricted with `allowed_roles`, and need approval unless a policy rule names
them, for example `{tool: "mcp__github__get_*", decision: allow}`. stdio
servers run in a locked-down container, never directly on the host. A server
that is unreachable at startup is retried in the background and its tools
appear once it connects (set `required: true` to refuse to start instead).

Set `chat: true` on a server to offer its tools in Chat as well, to models
that can call tools. The same roles and policy apply; a call the policy
answers with "ask" shows **Approve** and **Deny** buttons to the chat's owner
and waits up to `chat.mcp_approval_timeout` (5 minutes). The result is
untrusted, so memories can't change later in that answer.

## SSO login

Configure `auth.oidc` and `server.public_url`, and register
`<public_url>/auth/oidc/callback` as the redirect URI with your IdP. Then:

```bash
harness login -server https://harness.example.com -provider okta
```

With two-step sign-in required (or on for the account), if the IdP reports
MFA in the ID token (`amr` with `mfa`, or a configured `acr`), that is the
second factor; otherwise the browser asks for a passkey or authenticator
code before the CLI gets its session. Set
`auth.oidc[].mfa: token` to require the IdP's MFA, or `harness` to always use
the harness's factors. See **Admin help → Two-step sign-in (MFA)**.

### Teams

**Admin → Teams** groups users. Add members by email, or give the team an SSO
group: its members are then the people whose sign-in carries that group in
`groups_claim`, updated at each sign-in. People share chats, coding sessions
and chat projects read-only with teams they are in, from the same Share
dialog; administrators give skills to teams from the skill's **Teams** button.
Leaving a team, unsharing or deleting the team ends access at once.

### SCIM provisioning

Set `scim.enabled: true` and `scim.token_env` (a variable holding a random
token of at least 32 characters), then point the identity provider's SCIM app
at `https://<server.public_url>/scim/v2` with that token as the bearer token.
The provider then creates accounts (with `scim.default_role`, default
viewer), updates their email and name, disables them (`active: false` signs
them out at once) and deletes them (scheduled with the usual grace period,
restorable until the purge). Its groups fill teams whose SSO group equals the
group's display name or external id; with SCIM on, sign-ins no longer change
teams. With `scim.role_mapping`, group changes also set the user's role to the
highest mapped role. Admin → Users marks SCIM-managed accounts with a badge.

## Subagents

In a Code session the agent can call `run_subagent` to hand a task to a
helper that works in the same workspace and returns a report, keeping long
investigations out of the main context. `explore` gets the read-only tools,
and several explore calls in one reply run at the same time
(`agent.subagents.max_parallel`); `general` gets all the session's tools and
runs one at a time. Projects add named subagents (**Projects → Subagents**:
description, instructions, tools, model), and admins add them for everyone
under `agent.subagents.definitions`. The agent may run a subagent on another
model the user's role may use, such as a fast local one. Every tool call a
subagent makes goes through the same policy, approvals and audit; subagents
can't start subagents, and `max_per_run`, `max_iterations` and `timeout`
bound them. Turn them off with `agent.subagents.disabled: true`, per session
or project by turning off `run_subagent`, or per role with a deny rule.

## Git repositories

Off by default. Set `encryption.key_env`, then `git.enabled: true` and one
entry per host under `git.hosts` (`type: github` or `gitlab`, plus `url` for
GitHub Enterprise or self-managed GitLab). Users connect under **Git
accounts** in the account menu (or `harness git token HOST`), either by
signing in through an app you register (`oauth.client_id`,
`oauth.client_secret_env`; callback `<server.public_url>/auth/git/callback`)
or with a pasted access token (`tokens: true`, the default). For GitHub, a
GitHub App with **Contents** and **Pull requests** read/write and
**Metadata** read, installed only where people may work, keeps access
narrow; `allowed_repos` (e.g. `acme/*`) narrows it further.

Pick a repository on **New** (or `harness new -repo github:acme/api@main`, or a
project's default repository). The server clones it into the workspace at the
first run. The agent commits with `git` in the sandbox; the server-side tools
`git_fetch`, `git_push` and `create_pull_request` use the user's token, which
never enters the sandbox. Pushes go only to a new branch named with
`git.branch_prefix` (default `harness/`), never with force, and push and
pull-request calls ask for approval unless auto-approved; a policy rule must
name them to allow them. Clones, fetches and pushes are limited by
`git.max_repo_bytes` and `git.timeout`.

```yaml
git:
  enabled: true
  hosts:
    - name: github
      type: github
      oauth: {client_id: Iv1.0123456789abcdef, client_secret_env: HARNESS_GITHUB_APP_SECRET}
      allowed_repos: ["acme/*"]
    - name: gitlab
      type: gitlab
      url: https://gitlab.example.com
```

## API sketch

```
POST /v1/sessions                     {model, title, config:{verify_commands, auto_approve, system_prompt}}
POST /v1/sessions/{id}/messages       {text}            → 202, run starts
GET  /v1/sessions/{id}/events         Accept: text/event-stream for live SSE
GET  /v1/sessions/{id}/approvals?status=pending
POST /v1/approvals/{id}               {decision: approve|deny, reason}
POST /v1/sessions/{id}/cancel
GET|POST /v1/sessions/{id}/queue · POST /v1/sessions/{id}/queue/next · DELETE /v1/sessions/{id}/queue/{qid}
GET|POST /v1/sessions/{id}/shares {email} · DELETE /v1/sessions/{id}/shares/{user_id}
GET  /v1/sessions/{id}/plan · GET /v1/sessions?scope=shared
GET  /v1/sessions/{id}/files?path=DIR              list a workspace directory
GET  /v1/sessions/{id}/files/content?path=FILE     download one file (attachment)
PUT  /v1/sessions/{id}/files/content?path=FILE     upload one file (raw body)
GET  /v1/sessions/{id}/archive?path=DIR            download a directory as tar.gz
POST /v1/sessions/{id}/archive?path=DIR            upload and extract a tar.gz
GET  /v1/sessions/{id}/environment · /context · /changes · /changes/diff?path=
POST /v1/sessions/{id}/changes/reset               mark changes reviewed
GET|POST /v1/projects · GET|PATCH|DELETE /v1/projects/{id}
GET  /v1/library · POST /v1/library/prompts · PUT /v1/library/files?name=
GET|POST /v1/schedules · PATCH|DELETE /v1/schedules/{id} · POST /v1/schedules/{id}/run
GET  /v1/search?q= · /v1/plugins · /v1/explore · GET|PUT /v1/me/prefs
GET  /v1/models · /v1/me · /v1/apikeys · /v1/admin/{users,audit}
POST /v1/admin/audit/verify · GET /v1/admin/audit/streams · GET|POST /v1/admin/backups
POST /v1/voice/transcriptions?model=  (raw audio) → {text} · POST /v1/voice/speech {text, model} → audio
POST /v1/chats/{id}/messages {text, image: true, image_size?, image_count?}   pictures from the image model
POST /v1/chats/{id}/messages {text, research: "standard"}   Research: answers with a plan to edit
POST /v1/chats/{id}/research {message_id, depth, plan}  start a research plan (streamed)
POST /v1/chats/{id}/messages {text, analyze: true}   Analyze: the model runs Python on the chat's files
GET|POST /v1/chat/assistants · GET|PATCH|DELETE /v1/chat/assistants/{id} · POST /v1/chats {assistant_id}
POST /v1/chat/assistants/{id}/publish · POST /v1/admin/assistants/{id}/approve {hash}
```

Every route is described in the in-app admin help (**Admin help → HTTP API**).

## LangChain bridge

For providers without a native adapter:

```bash
cd bridges/langchain && pip install -r requirements.txt langchain-mistralai
```

```bash
BRIDGE_SECRET=$(openssl rand -hex 32) BRIDGE_ALLOWED_PROVIDERS=mistralai uvicorn server:app --host 127.0.0.1 --port 8765
```

Then add a `type: langchain` provider with `model_provider: mistralai` and
`api_key_env: BRIDGE_SECRET`.

## Development

```bash
make test     # unit + end-to-end tests (Docker sandbox tests skip if no daemon)
```

To also test the store against real databases, set
`HARNESS_TEST_POSTGRES_DSN` / `HARNESS_TEST_MYSQL_DSN`. CI does this.

## License

Copyright (C) 2026 pcmerc

llm-open-harness is free software: you can redistribute it and/or modify it
under the terms of the GNU General Public License as published by the Free
Software Foundation, either version 3 of the License, or (at your option) any
later version (SPDX: `GPL-3.0-or-later`).

It is distributed in the hope that it will be useful, but WITHOUT ANY
WARRANTY; without even the implied warranty of MERCHANTABILITY or FITNESS FOR
A PARTICULAR PURPOSE. See the GNU General Public License for more details.

The full license text is in [LICENSE](LICENSE). Release archives include it,
and the container images carry the `org.opencontainers.image.licenses` label.
Bundled third-party code keeps its own license, for example Mermaid (MIT) in
`internal/server/ui/vendor/`.
