package metrics

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

// The harness's metrics. Labels never hold user ids, emails, prompts or
// paths.
var (
	BuildInfo = Default.Gauge("harness_build_info", "Always 1; labels name the running build.", "version", "go_version")

	HTTPRequests = Default.Counter("harness_http_requests_total", "HTTP API requests by route pattern, method and status code.", "route", "method", "code")
	HTTPDuration = Default.Histogram("harness_http_request_duration_seconds", "HTTP API request time by route pattern. Streams count until they close.", DurationBuckets, "route")

	LLMRequests   = Default.Counter("harness_llm_requests_total", "Model requests by provider, model and outcome (ok or error).", "provider", "model", "outcome")
	LLMDuration   = Default.Histogram("harness_llm_request_duration_seconds", "Model request time, retries included.", DurationBuckets, "provider", "model")
	AuditStreamed = Default.Counter("harness_audit_stream_events_total", "Audit events sent to an audit stream, by stream and outcome (delivered, failed).", "stream", "outcome")
	AuditBacklog  = Default.Gauge("harness_audit_stream_backlog", "Audit events not yet delivered to an audit stream.", "stream")
	Backups       = Default.Counter("harness_backups_total", "Backup runs by outcome (ok, failed).", "outcome")
	BackupLastOK  = Default.Gauge("harness_backup_last_success_timestamp_seconds", "When this replica last finished a backup (Unix time).")
	LLMFallbacks  = Default.Counter("harness_llm_fallbacks_total", "Requests moved to a fallback model after an outage, by model and fallback.", "model", "fallback")
	LLMTokens     = Default.Counter("harness_llm_tokens_total", "Tokens by provider, model and kind (input, output, cache_read, cache_write). Input includes cached tokens.", "provider", "model", "kind")

	ToolCalls = Default.Counter("harness_tool_calls_total", "Tool calls by where they ran (code or chat), tool and outcome (ok or error). MCP tools are named mcp:<server>; names the model made up count as unknown.", "source", "tool", "outcome")

	RunsActive = Default.Gauge("harness_runs_active", "Runs in progress on this replica (code or chat).", "kind")
	Runs       = Default.Counter("harness_runs_total", "Finished runs on this replica by kind and outcome.", "kind", "outcome")

	RateLimited = Default.Counter("harness_rate_limited_total", "Requests refused by the rate limiter, by reason (limit, concurrent_runs or unavailable).", "reason")
	MailSent    = Default.Counter("harness_mail_total", "Emails by outcome (sent, failed or skipped).", "outcome")
)

// ToolLabel is the tool label for a call: "unknown" for a name that isn't a
// real tool (a model can make up any name), mcp:<server> for MCP tools.
func ToolLabel(name string, known bool) string {
	if !known {
		return "unknown"
	}
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		srv, _, _ := strings.Cut(rest, "__")
		return "mcp:" + srv
	}
	return name
}

// Outcome is "error" when failed, else "ok".
func Outcome(failed bool) string {
	if failed {
		return "error"
	}
	return "ok"
}

// Handler serves Default at /metrics. With a token, requests must send
// "Authorization: Bearer <token>"; it is compared in constant time.
func Handler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if token != "" {
			got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodHead {
			return
		}
		_ = Default.Write(w)
	})
}
