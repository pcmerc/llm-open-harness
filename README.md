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
| **Model backends** | Anthropic, OpenAI and any OpenAI-compatible server (vLLM, llama.cpp, LM Studio, OpenRouter, Groq…), Ollama, AWS Bedrock (Converse API, SigV4 or API key), Google Vertex AI (Gemini and Claude), plus a **LangChain bridge** for everything else. Retries use backoff and jitter. |
| **Tools** | `read_file`, `write_file`, `edit_file`, `list_dir`, `search_files`, `bash`, and `http_fetch` (host allowlist + SSRF-safe). Inputs are decoded strictly against JSON Schema. |
| **Sandbox** | Each command runs in a fresh Docker container: no network, read-only rootfs, all capabilities dropped, non-root, resource-limited. gVisor is optional. |
| **Context** | Durable sessions in a DB, automatic **compaction** that summarizes history before the context window fills, history repair after crashes, and per-tool output caps. |
| **Guardrails** | Policy rules (allow/ask/deny by tool, argument and role), **human approval gates**, per-IP and per-user rate limits, a concurrent-run cap, daily token budgets, and model access by role. |
| **Self-verification** | Per-session `verify_commands` run when the model says it's done. Failures go back to the model to fix. |
| **Users** | OIDC SSO (Okta, Entra ID, Google, any OIDC IdP) with group→role mapping, API keys, admin/operator/viewer roles, and an audit log. |
| **Scale** | Stateless replicas with SQLite, Postgres or MySQL. Session leases give one runner per session across the cluster, and events stream over SSE from any replica. |

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and [docs/SECURITY.md](docs/SECURITY.md).

## Quick start (local, no SSO)

```bash
make build
```

```bash
cp harness.example.yaml harness.yaml   # trim providers/models/oidc to what you use
```

```bash
make sandbox-image                      # or set sandbox.image: alpine:3.20
```

```bash
export ANTHROPIC_API_KEY=...            # whichever providers you configured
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

## SSO login

Configure `auth.oidc` and `server.public_url`, and register
`<public_url>/auth/oidc/callback` as the redirect URI with your IdP. Then:

```bash
harness login -server https://harness.example.com -provider okta
```

## API sketch

```
POST /v1/sessions                     {model, title, config:{verify_commands, auto_approve, system_prompt}}
POST /v1/sessions/{id}/messages       {text}            → 202, run starts
GET  /v1/sessions/{id}/events         Accept: text/event-stream for live SSE
GET  /v1/sessions/{id}/approvals?status=pending
POST /v1/approvals/{id}               {decision: approve|deny, reason}
POST /v1/sessions/{id}/cancel
GET  /v1/models · /v1/me · /v1/apikeys · /v1/admin/{users,audit}
```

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

MIT
