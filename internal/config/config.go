// Package config loads and validates harness configuration.
//
// Security rule: secrets are never written inline in the config file. Fields
// ending in "_env" name an environment variable that holds the secret, and
// ${VAR} expansion is supported only in the database DSN.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/pcmerc/llm-open-harness/internal/egress"
	"github.com/pcmerc/llm-open-harness/internal/seal"
)

type Config struct {
	Server    Server           `yaml:"server"`
	Database  Database         `yaml:"database"`
	Auth      Auth             `yaml:"auth"`
	Providers []ProviderConfig `yaml:"providers"`
	Models    []ModelConfig    `yaml:"models"`
	Agent     Agent            `yaml:"agent"`
	Sandbox   Sandbox          `yaml:"sandbox"`
	Tools     Tools            `yaml:"tools"`
	RateLimit RateLimit        `yaml:"rate_limit"`
	Policy    Policy           `yaml:"policy"`
	// MCPServers are Model Context Protocol servers whose tools are offered
	// to the model. Only administrators (via this file) can add them.
	MCPServers []MCPServer `yaml:"mcp_servers"`
	Library    Library     `yaml:"library"`
	Scheduler  Scheduler   `yaml:"scheduler"`
	// Templates are starter tasks shown in Explore, in addition to the
	// built-in ones.
	Templates []Template `yaml:"templates"`
	// Encryption encrypts user data in the database, library files and
	// workspace baselines at rest. Off unless key_env is set.
	Encryption Encryption `yaml:"encryption"`
	// Mail sends notification emails over SMTP. Off unless smtp_host is set.
	Mail Mail `yaml:"mail"`
	// Chat is the chat harness: conversations with a model in the web UI,
	// separate from coding sessions.
	Chat Chat `yaml:"chat"`
	// Skills are reusable instructions that models load when a task
	// calls for them, in Chat and in coding sessions.
	Skills Skills `yaml:"skills"`
	// Metrics serves Prometheus metrics on a separate address. Off by default.
	Metrics Metrics `yaml:"metrics"`
	// Usage sets how token usage is reported to administrators.
	Usage Usage `yaml:"usage"`
	// Budgets limits spending per month (teams set theirs in the admin UI).
	Budgets Budgets `yaml:"budgets"`
	// Retention deletes old data automatically and sets how long a
	// deleted account can be restored. Every rule is off by default.
	Retention Retention `yaml:"retention"`
	// SCIM lets an identity provider create, update and deactivate users
	// and fill teams through SCIM 2.0 at /scim/v2. Off by default.
	SCIM SCIM `yaml:"scim"`
	Git  Git  `yaml:"git"`
	// Embeddings turns on search by meaning: Chat documents and project
	// files, and the Search page, are ranked by an embedding model as well
	// as by words. Off unless provider is set.
	Embeddings Embeddings `yaml:"embeddings"`
	// Guard keeps secrets and administrator-defined sensitive text from
	// every model: masked by default.
	Guard Guard `yaml:"guard"`
	// Audit streams audit events to a SIEM, syslog, a file or stdout.
	Audit Audit `yaml:"audit"`
	// Backup writes encrypted backups to a directory or S3.
	Backup Backup `yaml:"backup"`
	// Voice is speech input and read-aloud.
	Voice Voice `yaml:"voice"`
	// Images is image generation in Chat.
	Images Images `yaml:"images"`
}

// Guard is the sensitive-data policy. Teams can override its actions.
type Guard struct {
	// Secrets is what happens to API keys, tokens, private keys and
	// passwords: mask (default), warn, block or off.
	Secrets string `yaml:"secrets"`
	// Patterns are the administrator's own kinds of sensitive text.
	Patterns []GuardPattern `yaml:"patterns"`
	// RestoreInFiles puts masked values back into the files a coding
	// session's model writes or edits, inside the sandbox only, so a
	// placeholder never replaces a real value in a file. Default true.
	RestoreInFiles *bool `yaml:"restore_in_files"`
}

// GuardPattern is one kind of sensitive text: a regular expression (RE2
// syntax) or a list of words matched whole and in any case.
type GuardPattern struct {
	Name     string   `yaml:"name"`
	Regex    string   `yaml:"regex"`
	Keywords []string `yaml:"keywords"`
	// Action is mask (default), warn, block or off.
	Action string `yaml:"action"`
}

// Embeddings configures the embedding model behind search by meaning.
type Embeddings struct {
	// Provider names a providers[] entry of type openai, a local preset,
	// ollama, bedrock or vertex. Empty turns embeddings off.
	Provider string `yaml:"provider"`
	// Model is the provider's embedding model id, e.g.
	// text-embedding-3-small, nomic-embed-text, amazon.titan-embed-text-v2:0
	// or text-embedding-005. Changing it re-indexes everything.
	Model string `yaml:"model"`
	// Dimensions asks for shorter vectors where the model allows it
	// (OpenAI text-embedding-3, Titan v2, Cohere v4, Vertex). 0 = the
	// model's default.
	Dimensions int `yaml:"dimensions"`
	// AllowedRoles may have their content indexed and their searches
	// embedded. Empty = all roles. Other users get keyword search only.
	AllowedRoles []string `yaml:"allowed_roles"`
	// QueryPrefix and DocumentPrefix are put before queries and indexed
	// text, for models trained with them (e.g. "search_query: " and
	// "search_document: " for nomic-embed-text, "query: " and "passage: "
	// for e5).
	QueryPrefix    string `yaml:"query_prefix"`
	DocumentPrefix string `yaml:"document_prefix"`
	// CloudForLocal lets a cloud embedding model read chats and sessions
	// that use a local model. Off by default: their text stays on your own
	// hardware and they get keyword search only.
	CloudForLocal bool `yaml:"cloud_for_local"`
	// BatchSize is the texts sent per request, default 32 (1-256).
	BatchSize int `yaml:"batch_size"`
	// MaxChunks is the passages indexed per document or project file,
	// default 400 (about 480 KB of text); the rest is found by words only.
	MaxChunks int `yaml:"max_chunks"`
	// Timeout is per request, default 60s.
	Timeout time.Duration `yaml:"timeout"`
	// IndexInterval is how often new and changed items are indexed for the
	// Search page, default 1m (10s-1h).
	IndexInterval time.Duration `yaml:"index_interval"`
	// Price per million input tokens, for the usage report.
	Price *Price `yaml:"price"`
}

// On reports whether embeddings are configured.
func (e Embeddings) On() bool { return e.Provider != "" }

// EmbeddingProviderType reports whether a provider type has an embeddings API.
func EmbeddingProviderType(t string) bool {
	if _, ok := LocalPresets[t]; ok {
		return true
	}
	switch t {
	case "openai", "ollama", "bedrock", "vertex":
		return true
	}
	return false
}

// SCIM configures SCIM 2.0 provisioning.
type SCIM struct {
	Enabled bool `yaml:"enabled"`
	// TokenEnv names the environment variable holding the bearer token the
	// identity provider sends (at least 32 characters). Required.
	TokenEnv string `yaml:"token_env"`
	// DefaultRole is the role of users SCIM creates. Default viewer.
	DefaultRole string `yaml:"default_role"`
	// RoleMapping maps SCIM group display names (or external ids) to
	// roles; the highest wins, else DefaultRole. When set, a user's role
	// follows their SCIM groups.
	RoleMapping map[string]string `yaml:"role_mapping"`
}

// Retention configures automatic deletion. A day count of 0 keeps data
// forever.
type Retention struct {
	// DeletionGraceDays is how long an account an administrator deleted
	// stays disabled, and can be restored, before its data is purged.
	// Default 30.
	DeletionGraceDays int `yaml:"deletion_grace_days"`
	// ChatDays deletes chats not used for this many days.
	ChatDays int `yaml:"chat_days"`
	// SessionDays deletes idle coding sessions, with their workspaces, not
	// used for this many days. Sessions a schedule continues are kept.
	SessionDays int `yaml:"session_days"`
	// AuditDays deletes audit entries older than this. At least 30.
	AuditDays int `yaml:"audit_days"`
	// UsageDays deletes usage records older than this.
	UsageDays int `yaml:"usage_days"`
	// Interval is how often the cleanup runs. Default 1h.
	Interval time.Duration `yaml:"interval"`
}

// Metrics serves Prometheus metrics. They never name users: labels are
// route patterns, provider, model and tool names and outcomes.
type Metrics struct {
	Enabled bool `yaml:"enabled"`
	// Addr is where /metrics listens, apart from the UI and API. Default
	// 127.0.0.1:9090. Any address other than loopback needs token_env.
	Addr string `yaml:"addr"`
	// TokenEnv names an environment variable holding a bearer token that
	// scrapers must send. When set, the variable must not be empty.
	TokenEnv string `yaml:"token_env"`
}

// Usage configures the admin usage report.
type Usage struct {
	// Currency labels the estimated costs worked out from models' price.
	// Default USD.
	Currency string `yaml:"currency"`
}

// Budgets configures monthly spending limits, worked out from models'
// prices in usage.currency. Teams get theirs in Admin -> Teams.
type Budgets struct {
	// DefaultMonthly limits each person who is in no team with a budget,
	// on their own. 0 (the default) means no limit.
	DefaultMonthly float64 `yaml:"default_monthly"`
	// WarnAt is the share of a budget at which people are warned. Default 0.8.
	WarnAt float64 `yaml:"warn_at"`
}

// Price is what a model costs per million tokens, for cost estimates in the
// usage report. Input is charged for uncached input tokens; cache_read and
// cache_write default to input when unset.
type Price struct {
	Input      float64  `yaml:"input"`
	Output     float64  `yaml:"output"`
	CacheRead  *float64 `yaml:"cache_read"`
	CacheWrite *float64 `yaml:"cache_write"`
}

// Chat configures the chat harness.
type Chat struct {
	// Disabled hides Chat and refuses its API.
	Disabled bool `yaml:"disabled"`
	// SystemPrompt replaces the built-in chat system prompt.
	SystemPrompt string `yaml:"system_prompt"`
	// MaxToolRounds bounds the tool calls (web fetch, memory) in one
	// answer. Default 5.
	MaxToolRounds int `yaml:"max_tool_rounds"`
	// MaxMessageChars bounds one user message. Default 100000.
	MaxMessageChars int `yaml:"max_message_chars"`
	// RunTimeout bounds one answer. Default 10m.
	RunTimeout time.Duration `yaml:"run_timeout"`
	// MCPApprovalTimeout is how long an answer waits for the user to
	// approve an MCP tool call (mcp_servers[].chat) before the call is
	// refused. Default 5m; at most run_timeout.
	MCPApprovalTimeout time.Duration   `yaml:"mcp_approval_timeout"`
	Attachments        ChatAttachments `yaml:"attachments"`
	WebFetch           ChatWebFetch    `yaml:"web_fetch"`
	WebSearch          ChatWebSearch   `yaml:"web_search"`
	Memory             ChatMemory      `yaml:"memory"`
	Projects           ChatProjects    `yaml:"projects"`
	Vision             ChatVision      `yaml:"vision"`
	Artifacts          ChatArtifacts   `yaml:"artifacts"`
	Code               ChatCode        `yaml:"code"`
	Research           ChatResearch    `yaml:"research"`
	Assistants         ChatAssistants  `yaml:"assistants"`
}

// ChatArtifacts are documents, code and diagrams kept beside a chat with
// every version: models that call tools use create_artifact and
// update_artifact, others write marked fenced blocks.
type ChatArtifacts struct {
	// Disabled turns artifacts off: no tools, no prompt guidance, and
	// fenced blocks stay ordinary code blocks. Stored ones stay readable.
	Disabled bool `yaml:"disabled"`
	// MaxBytes bounds one artifact version. Default 256 KiB, at most 2 MiB.
	MaxBytes int `yaml:"max_bytes"`
	// MaxPerChat bounds the artifacts in one chat. Default 50, at most 500.
	MaxPerChat int `yaml:"max_per_chat"`
	// MaxVersions is how many versions of an artifact are kept; older ones
	// are deleted. Default 50, at most 500.
	MaxVersions int `yaml:"max_versions"`
	// PDFPageSize is the page size of PDF downloads: a4 (default) or letter.
	PDFPageSize string `yaml:"pdf_page_size"`
	// PDFFont is a TrueType font file (.ttf or .ttc, at most 30 MB) embedded
	// in PDF downloads, subset to the characters used, for text the
	// built-in PDF fonts can't show (Greek, Cyrillic, CJK and others). The
	// font's license must allow embedding. Empty: built-in fonts only.
	PDFFont string `yaml:"pdf_font"`
	// Converters bounds the Word, Excel, PowerPoint and PDF files being
	// made at once. Default 4.
	Converters int `yaml:"converters"`
}

// ChatVision names a model that reads pictures and scanned PDF pages for
// chat models that can't, so that text-only models (often local ones) can
// use them too. What it reads is stored with the file and reused.
type ChatVision struct {
	// Model is the alias of a configured model that takes images
	// (models[].attachments includes image). Empty turns this off.
	Model string `yaml:"model"`
	// CloudForLocal lets a cloud vision model read files from chats with a
	// local model. Off by default, so files sent to a local model stay on
	// your own hardware (see providers[].local).
	CloudForLocal bool `yaml:"cloud_for_local"`
	// MaxPages bounds how many pages of a scanned PDF are read. Default 20,
	// at most 200. Pages are rendered with pdftoppm (poppler-utils); without
	// it, or with read_scanned_pdfs: false, only pictures are read.
	MaxPages        int   `yaml:"max_pages"`
	ReadScannedPDFs *bool `yaml:"read_scanned_pdfs"`
	// Timeout bounds the reading of one picture or page. Default 2m.
	Timeout time.Duration `yaml:"timeout"`
}

// ScannedPDFs reports whether scanned PDF pages may be read. Default on.
func (v ChatVision) ScannedPDFs() bool { return v.ReadScannedPDFs == nil || *v.ReadScannedPDFs }

// ChatAttachments limits files attached to chat messages.
type ChatAttachments struct {
	MaxBytes      int64 `yaml:"max_bytes"`       // per file, default 10 MiB
	MaxPerMessage int   `yaml:"max_per_message"` // default 5
	// LibreOffice reads Word, Excel and PowerPoint 97-2003 files (.doc,
	// .xls, .ppt) by converting them with headless LibreOffice (soffice on
	// PATH), for better fidelity than the built-in readers, which are used
	// when it is off, missing or fails. Off by default: LibreOffice then
	// parses uploaded files.
	LibreOffice bool `yaml:"libreoffice"`
}

// ChatWebFetch lets the model read web pages. It may only fetch URLs that
// appear in the user's own messages, or any URL on allowed_hosts.
type ChatWebFetch struct {
	Disabled     bool          `yaml:"disabled"`
	AllowedHosts []string      `yaml:"allowed_hosts"` // fetched without the user giving the URL
	MaxBytes     int64         `yaml:"max_bytes"`     // downloaded per page, default 2 MiB
	MaxChars     int           `yaml:"max_chars"`     // page text given to the model, default 40000
	Timeout      time.Duration `yaml:"timeout"`       // per fetch, default 20s
}

// ChatWebSearch lets Chat search the web when the user turns search on for
// a message. Models that call tools get a web_search tool; for the others
// one short extra call decides whether to search and what for.
type ChatWebSearch struct {
	// Provider is searxng, brave or tavily; empty turns search off.
	Provider string `yaml:"provider"`
	// URL is the SearXNG base URL (https, or http on loopback or with
	// allow_insecure_http). Brave and Tavily use their own endpoints.
	URL               string `yaml:"url"`
	AllowInsecureHTTP bool   `yaml:"allow_insecure_http"`
	// APIKeyEnv names the env var holding the API key (required for brave
	// and tavily; optional for searxng, sent as a bearer token).
	APIKeyEnv  string `yaml:"api_key_env"`
	MaxResults int    `yaml:"max_results"` // per search, default 5, at most 20
	// ReadPages is how many top result pages are read for models without
	// tools. Default 2, at most 5; 0 gives them the result list only.
	ReadPages *int          `yaml:"read_pages"`
	Timeout   time.Duration `yaml:"timeout"` // per search, default 15s
}

// PagesToRead is read_pages with its default.
func (w ChatWebSearch) PagesToRead() int {
	if w.ReadPages == nil {
		return 2
	}
	return *w.ReadPages
}

// ChatMemory lets the model save short memories about a user.
type ChatMemory struct {
	Disabled bool `yaml:"disabled"`
	MaxItems int  `yaml:"max_items"` // per user, default 100
	MaxChars int  `yaml:"max_chars"` // per memory, default 500
}

// ChatProjects limits chat projects and their knowledge files.
type ChatProjects struct {
	MaxProjects   int   `yaml:"max_projects"`    // per user, default 100
	MaxFiles      int   `yaml:"max_files"`       // per project, default 20
	MaxTotalBytes int64 `yaml:"max_total_bytes"` // text per project, default 2 MiB
}

// Encryption names the env vars holding data-encryption keys (32 bytes,
// as 64 hex characters or base64). New data is sealed with key_env;
// previous_key_envs are only used to read data sealed before a rotation.
type Encryption struct {
	KeyEnv          string   `yaml:"key_env"`
	PreviousKeyEnvs []string `yaml:"previous_key_envs"`
}

// Enabled reports whether encryption at rest is configured.
func (e Encryption) Enabled() bool { return e.KeyEnv != "" }

// Keyring loads the keys from the environment. It returns nil, nil when
// encryption is off. Errors name the env var, never its value.
func (e Encryption) Keyring() (*seal.Keyring, error) {
	if !e.Enabled() {
		return nil, nil
	}
	load := func(name string) ([]byte, error) {
		v := os.Getenv(name)
		if v == "" {
			return nil, fmt.Errorf("config: encryption key env var %s is not set", name)
		}
		k, err := seal.ParseKey(v)
		if err != nil {
			return nil, fmt.Errorf("config: env var %s: %w", name, err)
		}
		return k, nil
	}
	cur, err := load(e.KeyEnv)
	if err != nil {
		return nil, err
	}
	var prev [][]byte
	for _, n := range e.PreviousKeyEnvs {
		k, err := load(n)
		if err != nil {
			return nil, err
		}
		prev = append(prev, k)
	}
	return seal.New(cur, prev...)
}

// Library stores users' saved prompts and files.
type Library struct {
	// Root holds saved files (one directory per user). Use shared storage
	// when running several replicas. Default: ./library
	Root         string `yaml:"root"`
	MaxFileBytes int64  `yaml:"max_file_bytes"` // default 25 MiB
	MaxItems     int    `yaml:"max_items"`      // per user, default 500
}

// Scheduler runs agent tasks on cron schedules.
type Scheduler struct {
	Disabled     bool          `yaml:"disabled"`
	PollInterval time.Duration `yaml:"poll_interval"` // default 30s
	MinInterval  time.Duration `yaml:"min_interval"`  // shortest gap between runs, default 15m
	MaxPerUser   int           `yaml:"max_per_user"`  // default 20
}

// Template is a starter task offered in Explore.
type Template struct {
	Name           string   `yaml:"name" json:"name"`
	Description    string   `yaml:"description" json:"description"`
	Category       string   `yaml:"category" json:"category"`
	Prompt         string   `yaml:"prompt" json:"prompt"`
	SystemPrompt   string   `yaml:"system_prompt" json:"system_prompt,omitempty"`
	VerifyCommands []string `yaml:"verify_commands" json:"verify_commands,omitempty"`
}

// MCPServer configures one MCP server. Its tools are exposed as
// mcp__<name>__<tool> and always go through policy and approval.
type MCPServer struct {
	Name      string `yaml:"name"`      // [a-z0-9_-], no "__"
	Transport string `yaml:"transport"` // http (streamable HTTP) | stdio

	// http: endpoint (https, or http on loopback) and secret headers taken
	// from environment variables, e.g. {Authorization: GITHUB_MCP_TOKEN}.
	URL        string            `yaml:"url"`
	HeadersEnv map[string]string `yaml:"headers_env"`

	// stdio: argv run inside a hardened container from image. The process
	// gets no workspace mount and no network unless network: bridge.
	Image   string            `yaml:"image"`
	Command []string          `yaml:"command"`
	EnvFrom map[string]string `yaml:"env_from"` // server env var -> host env var
	Network string            `yaml:"network"`  // none (default) | bridge
	Memory  string            `yaml:"memory"`
	CPUs    string            `yaml:"cpus"`
	// AllowUnsandboxed runs a stdio server directly on the host when
	// image is empty. Development only.
	AllowUnsandboxed bool `yaml:"allow_unsandboxed"`

	AllowedRoles []string `yaml:"allowed_roles"` // empty = every role
	Tools        []string `yaml:"tools"`         // allowlist of server tool names; empty = all
	// Chat offers this server's tools in Chat too (models with tool
	// calling), with the same roles, policy and approvals. Off by default.
	Chat bool `yaml:"chat"`
	// TrustAnnotations honours the server's readOnlyHint, letting policy
	// auto-allow tools the server claims are read-only. Off by default:
	// annotations are self-reported by the server.
	TrustAnnotations bool          `yaml:"trust_annotations"`
	Timeout          time.Duration `yaml:"timeout"`
	// Required makes startup fail if the server cannot be reached.
	Required bool `yaml:"required"`
}

type Server struct {
	Addr         string `yaml:"addr"`
	PublicURL    string `yaml:"public_url"`
	TLSCertFile  string `yaml:"tls_cert_file"`
	TLSKeyFile   string `yaml:"tls_key_file"`
	MaxBodyBytes int64  `yaml:"max_body_bytes"`
	// MaxUploadBytes bounds one workspace upload request (file or archive).
	MaxUploadBytes int64 `yaml:"max_upload_bytes"`
	// MaxWorkspaceBytes bounds archive downloads and extracted uploads.
	MaxWorkspaceBytes int64 `yaml:"max_workspace_bytes"`
	// TrustProxyHeaders enables X-Forwarded-For for client IPs. Only enable
	// behind a reverse proxy that overwrites the header.
	TrustProxyHeaders bool `yaml:"trust_proxy_headers"`
}

type Database struct {
	Driver string `yaml:"driver"` // sqlite | postgres | mysql
	DSN    string `yaml:"dsn"`
}

type OIDCProvider struct {
	Name            string            `yaml:"name"` // okta | entra | google | any label
	Issuer          string            `yaml:"issuer"`
	ClientID        string            `yaml:"client_id"`
	ClientSecretEnv string            `yaml:"client_secret_env"`
	Scopes          []string          `yaml:"scopes"`
	AllowedDomains  []string          `yaml:"allowed_domains"`
	GroupsClaim     string            `yaml:"groups_claim"`
	RoleMapping     map[string]string `yaml:"role_mapping"` // group -> role
	DefaultRole     string            `yaml:"default_role"` // "" = deny users with no mapped group
	// MFA is how this provider's sign-ins meet auth.mfa: auto (default)
	// accepts an MFA the ID token reports and otherwise asks for the
	// harness's own factor; token refuses sign-ins whose token reports no
	// MFA; harness always asks for the harness's own factor.
	MFA string `yaml:"mfa"`
	// MFAAMR lists the amr claim values that mean MFA happened (default
	// [mfa]); MFAACR lists acr values that do (default none).
	MFAAMR []string `yaml:"mfa_amr"`
	MFAACR []string `yaml:"mfa_acr"`
	// MFAACRValues is sent to the provider as acr_values, to ask it for
	// MFA (for example a phishing-resistant policy).
	MFAACRValues string `yaml:"mfa_acr_values"`
}

type Auth struct {
	OIDC       []OIDCProvider `yaml:"oidc"`
	SessionTTL time.Duration  `yaml:"session_ttl"`
	// BootstrapAdminEmails are promoted to admin on first login.
	BootstrapAdminEmails []string `yaml:"bootstrap_admin_emails"`
	// TokenPepperEnv names the env var holding the secret (>= 32 bytes) used
	// to HMAC tokens before storage. Default HARNESS_TOKEN_PEPPER. Changing
	// it invalidates all API keys and sessions.
	TokenPepperEnv string `yaml:"token_pepper_env"`
	// MFA is multi-factor authentication for sign-ins.
	MFA MFA `yaml:"mfa"`
	// APIKeys controls API keys.
	APIKeys APIKeys `yaml:"api_keys"`
}

type ProviderConfig struct {
	Name string `yaml:"name"`
	// Type is anthropic|openai|ollama|bedrock|vertex|vertex-claude|langchain,
	// or a local preset: vllm|sglang|lmstudio|llamacpp|localai|tgi.
	Type          string        `yaml:"type"`
	BaseURL       string        `yaml:"base_url"`
	APIKeyEnv     string        `yaml:"api_key_env"`
	Region        string        `yaml:"region"`
	Project       string        `yaml:"project"`
	Location      string        `yaml:"location"`
	ModelProvider string        `yaml:"model_provider"` // langchain only
	Timeout       time.Duration `yaml:"timeout"`
	MaxRetries    int           `yaml:"max_retries"`
	// StreamUsage asks OpenAI-compatible servers for token usage while
	// streaming (stream_options.include_usage). Default true; set false for
	// a server that rejects the field.
	StreamUsage *bool `yaml:"stream_usage"`
	// AllowInsecureHTTP permits a plain-http base_url to a host other than
	// loopback (e.g. a GPU box on a private network). Off by default:
	// prompts, code and API keys would cross the network unencrypted.
	AllowInsecureHTTP bool `yaml:"allow_insecure_http"`
	// Local marks a provider that runs on your own hardware or network.
	// Unset, it is worked out from the type and address: hosted APIs
	// (anthropic, bedrock, vertex, vertex-claude, langchain) are cloud;
	// others are local when base_url is on a loopback or private address,
	// or a name like localhost, *.local, *.internal, *.lan or a bare host
	// name. Chat uses it to keep files from local chats off cloud models
	// (chat.vision.cloud_for_local).
	Local *bool `yaml:"local"`
}

type ModelConfig struct {
	Alias         string   `yaml:"alias"`
	Provider      string   `yaml:"provider"`
	Model         string   `yaml:"model"`
	MaxTokens     int      `yaml:"max_tokens"`
	ContextWindow int      `yaml:"context_window"`
	AllowedRoles  []string `yaml:"allowed_roles"` // empty = all roles
	// PromptCache marks prompt-cache breakpoints (anthropic, vertex-claude,
	// and bedrock models that support it, e.g. Claude or Nova). Default off.
	// OpenAI-compatible servers and Gemini cache automatically and ignore it.
	PromptCache *bool `yaml:"prompt_cache"`
	// Efforts lists the reasoning effort levels users may pick for this
	// model, in the order shown. Empty hides the effort choice and sends no
	// effort. Each level must be one the provider type accepts (EffortLevels).
	Efforts []string `yaml:"efforts"`
	// DefaultEffort is sent when a session has not picked a level. Empty
	// leaves the provider's own default. Must be one of Efforts.
	DefaultEffort string `yaml:"default_effort"`
	// Tools offers the agent's tools to the model. Default true; set false
	// for a model or server without tool calling: it can then only answer
	// in text (no commands, no file edits).
	Tools *bool `yaml:"tools"`
	// Attachments lists the file kinds chat users may attach for this model
	// ("image", "pdf"). Unset uses the provider type's default
	// (DefaultAttachments); an empty list turns attachments off.
	Attachments *[]string `yaml:"attachments"`
	// Price per million tokens, for estimated costs in the usage report.
	// Unset shows tokens only.
	Price *Price `yaml:"price"`
	// Fallbacks are tried in order when this model's provider has an
	// outage (after its own retries), before any answer text was shown.
	// Each must be usable by every role that can use this model.
	Fallbacks []string `yaml:"fallbacks"`
	// FallbackToCloud lets a model on a local provider fall back to cloud
	// models. Off by default: prompts meant to stay on your servers would
	// otherwise reach a cloud provider during an outage.
	FallbackToCloud bool `yaml:"fallback_to_cloud"`
}

// attachmentKinds lists, per provider type, the file kinds its adapter can
// send. Local OpenAI-compatible servers take images (vision models) only.
var attachmentKinds = map[string][]string{
	"anthropic":     {"image", "pdf"},
	"vertex-claude": {"image", "pdf"},
	"bedrock":       {"image", "pdf"},
	"openai":        {"image", "pdf"},
	"vertex":        {"image"},
	"ollama":        {"image"},
}

// defaultAttachments are on without configuration: hosted APIs whose
// current models take them. Local servers and models vary, so they are
// opt-in there.
var defaultAttachments = map[string][]string{
	"anthropic":     {"image", "pdf"},
	"vertex-claude": {"image", "pdf"},
	"bedrock":       {"image", "pdf"},
	"openai":        {"image", "pdf"},
	"vertex":        {"image"},
}

// AttachmentKinds returns the file kinds a provider type can send.
func AttachmentKinds(providerType string) []string {
	if _, ok := LocalPresets[providerType]; ok {
		return []string{"image"}
	}
	return attachmentKinds[providerType]
}

// ModelAttachments resolves the kinds users may attach for model m.
func ModelAttachments(m ModelConfig, providerType string) []string {
	if m.Attachments != nil {
		return slices.Clone(*m.Attachments)
	}
	return slices.Clone(defaultAttachments[providerType])
}

func validateAttachments(m ModelConfig, providerType string) error {
	if m.Attachments == nil {
		return nil
	}
	allowed := AttachmentKinds(providerType)
	seen := map[string]bool{}
	for _, k := range *m.Attachments {
		if !slices.Contains(allowed, k) {
			if len(allowed) == 0 {
				return fmt.Errorf("config: model %q: provider type %q can't send attachments; remove attachments", m.Alias, providerType)
			}
			return fmt.Errorf("config: model %q: attachment kind %q is not one of %s for %s", m.Alias, k, strings.Join(allowed, ", "), providerType)
		}
		if seen[k] {
			return fmt.Errorf("config: model %q: duplicate attachment kind %q", m.Alias, k)
		}
		seen[k] = true
	}
	return nil
}

// effortLevels lists, per provider type, the effort values its adapter sends:
// output_config.effort for Claude, reasoning_effort for OpenAI-compatible
// servers and Gemini, think for Ollama. Bedrock and the LangChain bridge
// have no effort field.
var effortLevels = map[string][]string{
	"anthropic":     {"low", "medium", "high", "xhigh", "max"},
	"vertex-claude": {"low", "medium", "high", "xhigh", "max"},
	"openai":        {"none", "minimal", "low", "medium", "high", "xhigh"},
	"vertex":        {"none", "minimal", "low", "medium", "high"},
	"ollama":        {"low", "medium", "high"},
}

// EffortLevels returns the effort values a provider type accepts.
func EffortLevels(providerType string) []string {
	if _, ok := LocalPresets[providerType]; ok {
		providerType = "openai" // reasoning_effort, e.g. gpt-oss on vLLM
	}
	return effortLevels[providerType]
}

type Agent struct {
	MaxIterations      int           `yaml:"max_iterations"`
	MaxToolOutputBytes int           `yaml:"max_tool_output_bytes"`
	CompactionRatio    float64       `yaml:"compaction_ratio"` // compact when est. tokens > ratio*context
	KeepRecentMessages int           `yaml:"keep_recent_messages"`
	MaxVerifyAttempts  int           `yaml:"max_verify_attempts"`
	ApprovalTimeout    time.Duration `yaml:"approval_timeout"`
	RunTimeout         time.Duration `yaml:"run_timeout"`
	SystemPrompt       string        `yaml:"system_prompt"`
	// DisableStreaming turns off token streaming to clients.
	DisableStreaming bool `yaml:"disable_streaming"`
	// ToolOutputHistory shortens older tool output in what is sent to the
	// model.
	ToolOutputHistory ToolOutputHistory `yaml:"tool_output_history"`
	// WebSearch offers coding sessions a web_search tool, through the
	// service in chat.web_search, for messages sent with Search on. Off by
	// default: queries leave the server even when the sandbox has no
	// network, so a workspace's contents could reach the search service.
	WebSearch bool `yaml:"web_search"`
	// Subagents lets the agent hand a task to a helper agent that works in
	// the same workspace and reports back.
	Subagents Subagents `yaml:"subagents"`
}

// Subagents configures the run_subagent tool of coding sessions.
type Subagents struct {
	// Disabled turns subagents off.
	Disabled bool `yaml:"disabled"`
	// MaxParallel is how many read-only subagents run at once (default 4).
	MaxParallel int `yaml:"max_parallel"`
	// MaxPerRun is how many subagents one run may start (default 20).
	MaxPerRun int `yaml:"max_per_run"`
	// MaxIterations is a subagent's limit of model calls (default 30).
	MaxIterations int `yaml:"max_iterations"`
	// Timeout bounds one subagent (default 20m).
	Timeout time.Duration `yaml:"timeout"`
	// Definitions are subagents offered in every session, besides the
	// built-in explore and general and the project's own.
	Definitions []SubagentDef `yaml:"definitions"`
}

// SubagentDef describes a named subagent.
type SubagentDef struct {
	Name         string `yaml:"name" json:"name"`
	Description  string `yaml:"description" json:"description"`
	Instructions string `yaml:"instructions" json:"instructions"`
	// Tools it may use; empty means the read-only tools.
	Tools []string `yaml:"tools" json:"tools,omitempty"`
	// Model is a model alias; empty uses the session's model.
	Model string `yaml:"model" json:"model,omitempty"`
}

// SubagentNameRE is the shape of a subagent name.
var SubagentNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// ValidateSubagent checks one definition; models are the known aliases.
func ValidateSubagent(d SubagentDef, models func(string) bool) string {
	switch {
	case !SubagentNameRE.MatchString(d.Name):
		return "subagent name must be 1-32 lowercase letters, digits, - or _, starting with a letter"
	case d.Name == "explore" || d.Name == "general":
		return "subagent name " + d.Name + " is built in"
	case strings.TrimSpace(d.Description) == "" || len(d.Description) > 300 || !utf8.ValidString(d.Description):
		return "subagent " + d.Name + ": description is required (max 300 bytes)"
	case len(d.Instructions) > 20000 || !utf8.ValidString(d.Instructions):
		return "subagent " + d.Name + ": instructions are too long (max 20000 bytes)"
	case len(d.Tools) > 100:
		return "subagent " + d.Name + ": too many tools"
	case d.Model != "" && models != nil && !models(d.Model):
		return "subagent " + d.Name + ": unknown model " + d.Model
	}
	for _, t := range d.Tools {
		if !toolNameRE.MatchString(t) {
			return "subagent " + d.Name + ": invalid tool name"
		}
	}
	return ""
}

var toolNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// ToolOutputHistory controls how earlier tool output is sent to the model.
// Tool results from before the last KeepTurns model turns that are longer
// than MinBytes are sent as a short preview with an id; the model calls
// read_tool_output to read the full text, which stays in the session.
type ToolOutputHistory struct {
	// Shorten turns it on. Unset means true.
	Shorten   *bool `yaml:"shorten"`
	KeepTurns int   `yaml:"keep_turns"`
	MinBytes  int   `yaml:"min_bytes"`
}

// Enabled reports whether older tool output is shortened. It defaults to true.
func (t ToolOutputHistory) Enabled() bool { return t.Shorten == nil || *t.Shorten }

type Sandbox struct {
	Mode          string        `yaml:"mode"` // docker | kubernetes | firecracker | local | none
	Image         string        `yaml:"image"`
	Memory        string        `yaml:"memory"`
	CPUs          string        `yaml:"cpus"`
	PidsLimit     int           `yaml:"pids_limit"`
	Network       string        `yaml:"network"` // none (default) | bridge | proxy
	Timeout       time.Duration `yaml:"timeout"`
	WorkspaceRoot string        `yaml:"workspace_root"`
	Runtime       string        `yaml:"runtime"` // docker --runtime / k8s RuntimeClass, e.g. runsc (gVisor)

	Kubernetes  KubernetesSandbox  `yaml:"kubernetes"`
	Firecracker FirecrackerSandbox `yaml:"firecracker"`
	Egress      Egress             `yaml:"egress"`
}

// Egress configures network: proxy. Sandboxes then have no route out
// except the harness egress proxy, which allows only these hosts and ports.
type Egress struct {
	AllowedHosts []string `yaml:"allowed_hosts"` // host names, IPs or "*.example.com"
	AllowedPorts []int    `yaml:"allowed_ports"` // default [443]
	Listen       string   `yaml:"listen"`        // proxy listen address in the server, default ":3128" (not used by firecracker)
	// ProxyAddress is the host:port sandboxes connect to: the egress relay
	// container (docker) or the harness egress Service (kubernetes).
	// Firecracker needs neither: VMs reach the proxy over vsock.
	ProxyAddress string `yaml:"proxy_address"`
	// DockerNetwork is the internal network docker sandboxes join. It must
	// exist, be internal, and have no host gateway (inhibit_ipv4).
	DockerNetwork  string `yaml:"docker_network"`
	MaxConnections int    `yaml:"max_connections"` // concurrent connections per command, default 32
}

// KubernetesSandbox runs commands as pods. Workspaces must live on an RWX
// PersistentVolumeClaim mounted at workspace_root in the server and
// available to sandbox pods in the same namespace.
type KubernetesSandbox struct {
	Namespace      string            `yaml:"namespace"`
	APIServer      string            `yaml:"api_server"` // default: in-cluster
	TokenEnv       string            `yaml:"token_env"`  // default: in-cluster service account token
	TokenFile      string            `yaml:"token_file"`
	CAFile         string            `yaml:"ca_file"`
	WorkspacePVC   string            `yaml:"workspace_pvc"`
	ServiceAccount string            `yaml:"service_account"`
	NodeSelector   map[string]string `yaml:"node_selector"`
	RunAsUser      int64             `yaml:"run_as_user"` // default: server uid (65534 if root)
}

// FirecrackerSandbox runs each command in a microVM. The rootfs image must
// contain the harness guest agent (cmd/fc-agent) as /sbin/init.
type FirecrackerSandbox struct {
	Binary     string `yaml:"binary"`
	Jailer     string `yaml:"jailer"` // strongly recommended in production
	Kernel     string `yaml:"kernel"`
	Rootfs     string `yaml:"rootfs"`
	ChrootBase string `yaml:"chroot_base"`
	UID        int    `yaml:"uid"` // jailer uid/gid for the VMM process
	GID        int    `yaml:"gid"`
	StateDir   string `yaml:"state_dir"` // sockets and per-VM files (no jailer)
}

type Tools struct {
	HTTPFetch struct {
		Enabled      bool     `yaml:"enabled"`
		AllowedHosts []string `yaml:"allowed_hosts"`
	} `yaml:"http_fetch"`
}

type RateLimit struct {
	// Backend: auto | memory | redis | database. auto = redis when
	// redis_url_env is set, else database for postgres/mysql, else memory.
	Backend     string `yaml:"backend"`
	RedisURLEnv string `yaml:"redis_url_env"` // env var holding redis:// or rediss:// URL
	// FailClosed rejects requests when the shared backend is unreachable.
	// Unset means true: an outage must not lift the limits. Set it to false
	// to favour availability (requests are then allowed and logged).
	FailClosed        *bool `yaml:"fail_closed"`
	RequestsPerMinute int   `yaml:"requests_per_minute"`
	Burst             int   `yaml:"burst"`
	TokensPerDay      int   `yaml:"tokens_per_day"`
	MaxConcurrentRuns int   `yaml:"max_concurrent_runs"`
}

// FailsClosed reports whether requests are rejected while the shared
// limiter backend is unreachable. It defaults to true.
func (r RateLimit) FailsClosed() bool { return r.FailClosed == nil || *r.FailClosed }

// PolicyRule is evaluated in order; first match wins.
type PolicyRule struct {
	Tool     string   `yaml:"tool"`     // tool name or "*"
	Match    string   `yaml:"match"`    // optional regex over the tool's primary argument
	Decision string   `yaml:"decision"` // allow | ask | deny
	Roles    []string `yaml:"roles"`    // empty = all roles
}

type Policy struct {
	Rules []PolicyRule `yaml:"rules"`
	// Default decision when no rule matches.
	Default string `yaml:"default"`
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Load reads, defaults and validates a YAML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

func Parse(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.applyDefaults()
	c.Database.DSN = envRef.ReplaceAllStringFunc(c.Database.DSN, func(m string) string {
		return os.Getenv(envRef.FindStringSubmatch(m)[1])
	})
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	def := func(p *int, v int) {
		if *p == 0 {
			*p = v
		}
	}
	if c.Server.Addr == "" {
		c.Server.Addr = "127.0.0.1:8080"
	}
	if c.Server.MaxBodyBytes == 0 {
		c.Server.MaxBodyBytes = 4 << 20
	}
	if c.Server.MaxUploadBytes == 0 {
		c.Server.MaxUploadBytes = 100 << 20
	}
	if c.Server.MaxWorkspaceBytes == 0 {
		c.Server.MaxWorkspaceBytes = 1 << 30
	}
	if c.Database.Driver == "" {
		c.Database.Driver = "sqlite"
	}
	if c.Metrics.Addr == "" {
		c.Metrics.Addr = "127.0.0.1:9090"
	}
	if c.Budgets.WarnAt == 0 {
		c.Budgets.WarnAt = 0.8
	}
	c.defaultStreams()
	c.defaultVoice()
	c.defaultImages()
	c.defaultCode()
	c.defaultResearch()
	c.defaultAssistants()
	c.defaultMFA()
	if c.Usage.Currency == "" {
		c.Usage.Currency = "USD"
	}
	if c.Retention.DeletionGraceDays == 0 {
		c.Retention.DeletionGraceDays = 30
	}
	if c.SCIM.DefaultRole == "" {
		c.SCIM.DefaultRole = "viewer"
	}
	if c.Retention.Interval == 0 {
		c.Retention.Interval = time.Hour
	}
	if c.Database.DSN == "" && c.Database.Driver == "sqlite" {
		c.Database.DSN = "file:harness.db"
	}
	if c.Auth.TokenPepperEnv == "" {
		c.Auth.TokenPepperEnv = "HARNESS_TOKEN_PEPPER"
	}
	if c.Auth.SessionTTL == 0 {
		c.Auth.SessionTTL = 12 * time.Hour
	}
	def(&c.Agent.MaxIterations, 50)
	def(&c.Agent.MaxToolOutputBytes, 64<<10)
	def(&c.Agent.KeepRecentMessages, 10)
	def(&c.Agent.MaxVerifyAttempts, 3)
	def(&c.Agent.ToolOutputHistory.KeepTurns, 4)
	def(&c.Agent.ToolOutputHistory.MinBytes, 2048)
	if c.Agent.CompactionRatio == 0 {
		c.Agent.CompactionRatio = 0.75
	}
	if c.Agent.ApprovalTimeout == 0 {
		c.Agent.ApprovalTimeout = 15 * time.Minute
	}
	def(&c.Embeddings.BatchSize, 32)
	def(&c.Embeddings.MaxChunks, 400)
	if c.Embeddings.Timeout == 0 {
		c.Embeddings.Timeout = 60 * time.Second
	}
	if c.Embeddings.IndexInterval == 0 {
		c.Embeddings.IndexInterval = time.Minute
	}
	def(&c.Agent.Subagents.MaxParallel, 4)
	def(&c.Agent.Subagents.MaxPerRun, 20)
	def(&c.Agent.Subagents.MaxIterations, 30)
	if c.Agent.Subagents.Timeout == 0 {
		c.Agent.Subagents.Timeout = 20 * time.Minute
	}
	if c.Agent.RunTimeout == 0 {
		c.Agent.RunTimeout = time.Hour
	}
	if c.Sandbox.Mode == "" {
		c.Sandbox.Mode = "docker"
	}
	def(&c.Chat.MaxToolRounds, 5)
	def(&c.Chat.MaxMessageChars, 100000)
	if c.Chat.MCPApprovalTimeout == 0 {
		c.Chat.MCPApprovalTimeout = 5 * time.Minute
	}
	if c.Chat.RunTimeout == 0 {
		c.Chat.RunTimeout = 10 * time.Minute
	}
	if c.Chat.Attachments.MaxBytes == 0 {
		c.Chat.Attachments.MaxBytes = 10 << 20
	}
	def(&c.Chat.Attachments.MaxPerMessage, 5)
	if c.Chat.WebFetch.MaxBytes == 0 {
		c.Chat.WebFetch.MaxBytes = 2 << 20
	}
	def(&c.Chat.WebFetch.MaxChars, 40000)
	if c.Chat.WebFetch.Timeout == 0 {
		c.Chat.WebFetch.Timeout = 20 * time.Second
	}
	def(&c.Chat.Memory.MaxItems, 100)
	def(&c.Chat.Memory.MaxChars, 500)
	def(&c.Chat.WebSearch.MaxResults, 5)
	if c.Chat.WebSearch.Timeout == 0 {
		c.Chat.WebSearch.Timeout = 15 * time.Second
	}
	def(&c.Chat.Vision.MaxPages, 20)
	if c.Chat.Vision.Timeout == 0 {
		c.Chat.Vision.Timeout = 2 * time.Minute
	}
	def(&c.Chat.Artifacts.MaxBytes, 256<<10)
	def(&c.Chat.Artifacts.MaxPerChat, 50)
	def(&c.Chat.Artifacts.MaxVersions, 50)
	def(&c.Chat.Artifacts.Converters, 4)
	if c.Chat.Artifacts.PDFPageSize == "" {
		c.Chat.Artifacts.PDFPageSize = "a4"
	}
	def(&c.Chat.Projects.MaxProjects, 100)
	def(&c.Chat.Projects.MaxFiles, 20)
	if c.Chat.Projects.MaxTotalBytes == 0 {
		c.Chat.Projects.MaxTotalBytes = 2 << 20
	}
	for i := range c.MCPServers {
		m := &c.MCPServers[i]
		if m.Timeout == 0 {
			m.Timeout = 60 * time.Second
		}
		if m.Network == "" {
			m.Network = "none"
		}
		if m.Memory == "" {
			m.Memory = "512m"
		}
		if m.CPUs == "" {
			m.CPUs = "1"
		}
	}
	if c.Sandbox.Image == "" {
		c.Sandbox.Image = "alpine:3.25"
	}
	if c.Sandbox.Memory == "" {
		c.Sandbox.Memory = "512m"
	}
	if c.Sandbox.CPUs == "" {
		c.Sandbox.CPUs = "1"
	}
	def(&c.Sandbox.PidsLimit, 256)
	if c.Sandbox.Network == "" {
		c.Sandbox.Network = "none"
	}
	if len(c.Sandbox.Egress.AllowedPorts) == 0 {
		c.Sandbox.Egress.AllowedPorts = []int{443}
	}
	if c.Sandbox.Egress.Listen == "" {
		c.Sandbox.Egress.Listen = ":3128"
	}
	if c.Sandbox.Egress.DockerNetwork == "" {
		c.Sandbox.Egress.DockerNetwork = "harness-egress"
	}
	def(&c.Sandbox.Egress.MaxConnections, 32)
	if c.Sandbox.Timeout == 0 {
		c.Sandbox.Timeout = 2 * time.Minute
	}
	if c.Library.Root == "" {
		c.Library.Root = "./library"
	}
	if c.Library.MaxFileBytes == 0 {
		c.Library.MaxFileBytes = 25 << 20
	}
	def(&c.Library.MaxItems, 500)
	if c.Scheduler.PollInterval == 0 {
		c.Scheduler.PollInterval = 30 * time.Second
	}
	if c.Scheduler.MinInterval == 0 {
		c.Scheduler.MinInterval = 15 * time.Minute
	}
	def(&c.Scheduler.MaxPerUser, 20)
	c.Mail.applyDefaults()
	c.Skills.applyDefaults()
	c.Git.applyDefaults()
	if c.Sandbox.WorkspaceRoot == "" {
		c.Sandbox.WorkspaceRoot = "./workspaces"
	}
	def(&c.RateLimit.RequestsPerMinute, 120)
	def(&c.RateLimit.Burst, 30)
	def(&c.RateLimit.MaxConcurrentRuns, 4)
	if c.RateLimit.Backend == "" || c.RateLimit.Backend == "auto" {
		switch {
		case c.RateLimit.RedisURLEnv != "":
			c.RateLimit.Backend = "redis"
		case c.Database.Driver != "sqlite":
			c.RateLimit.Backend = "database"
		default:
			c.RateLimit.Backend = "memory"
		}
	}
	if c.Policy.Default == "" {
		c.Policy.Default = "ask"
	}
	for i := range c.Models {
		def(&c.Models[i].MaxTokens, 4096)
		def(&c.Models[i].ContextWindow, 128000)
	}
}

func validateEfforts(m ModelConfig, providerType string) error {
	if len(m.Efforts) == 0 {
		if m.DefaultEffort != "" {
			return fmt.Errorf("config: model %q: default_effort needs efforts", m.Alias)
		}
		return nil
	}
	allowed := EffortLevels(providerType)
	if len(allowed) == 0 {
		return fmt.Errorf("config: model %q: provider type %q has no effort setting; remove efforts", m.Alias, providerType)
	}
	seen := map[string]bool{}
	for _, e := range m.Efforts {
		if !slices.Contains(allowed, e) {
			return fmt.Errorf("config: model %q: effort %q is not one of %s for %s", m.Alias, e, strings.Join(allowed, ", "), providerType)
		}
		if seen[e] {
			return fmt.Errorf("config: model %q: duplicate effort %q", m.Alias, e)
		}
		seen[e] = true
	}
	if m.DefaultEffort != "" && !seen[m.DefaultEffort] {
		return fmt.Errorf("config: model %q: default_effort %q is not in efforts", m.Alias, m.DefaultEffort)
	}
	return nil
}

var validRoles = map[string]bool{"admin": true, "operator": true, "viewer": true}

// Validate checks semantic constraints.
func (c *Config) Validate() error {
	if err := c.validateEnvNames(); err != nil {
		return err
	}
	switch c.Database.Driver {
	case "sqlite", "postgres", "mysql":
	default:
		return fmt.Errorf("config: unsupported database driver %q", c.Database.Driver)
	}
	if err := c.validateChat(); err != nil {
		return err
	}
	if err := c.validateGit(); err != nil {
		return err
	}
	if err := c.validateSkills(); err != nil {
		return err
	}
	if err := c.validateMetrics(); err != nil {
		return err
	}
	if err := c.validateSubagents(); err != nil {
		return err
	}
	if b := c.Budgets; b.DefaultMonthly < 0 || b.DefaultMonthly > 1e9 || b.WarnAt <= 0 || b.WarnAt > 1 {
		return fmt.Errorf("config: budgets.default_monthly must be 0 to 1e9 and budgets.warn_at above 0 and at most 1")
	}
	if err := c.validateGuard(); err != nil {
		return err
	}
	if err := c.validateStreams(); err != nil {
		return err
	}
	if err := c.validateBackup(); err != nil {
		return err
	}
	if err := c.validateVoice(); err != nil {
		return err
	}
	if err := c.validateImages(); err != nil {
		return err
	}
	if err := c.validateCode(); err != nil {
		return err
	}
	if err := c.validateResearch(); err != nil {
		return err
	}
	if err := c.validateAssistants(); err != nil {
		return err
	}
	if err := c.validateEmbeddings(); err != nil {
		return err
	}
	if h := c.Agent.ToolOutputHistory; h.KeepTurns < 1 || h.MinBytes < 0 {
		return fmt.Errorf("config: agent.tool_output_history needs keep_turns >= 1 and min_bytes >= 0")
	}
	switch c.RateLimit.Backend {
	case "memory", "database":
	case "redis":
		if c.RateLimit.RedisURLEnv == "" {
			return fmt.Errorf("config: rate_limit.backend=redis requires redis_url_env")
		}
	default:
		return fmt.Errorf("config: rate_limit.backend must be auto|memory|redis|database")
	}
	switch c.Sandbox.Mode {
	case "docker", "local", "none":
	case "kubernetes":
		k := c.Sandbox.Kubernetes
		if k.Namespace == "" || k.WorkspacePVC == "" {
			return fmt.Errorf("config: sandbox.kubernetes needs namespace and workspace_pvc")
		}
	case "firecracker":
		f := c.Sandbox.Firecracker
		if f.Kernel == "" || f.Rootfs == "" {
			return fmt.Errorf("config: sandbox.firecracker needs kernel and rootfs")
		}
		if f.Jailer != "" && (f.UID <= 0 || f.GID <= 0) {
			return fmt.Errorf("config: sandbox.firecracker.jailer requires a non-root uid and gid")
		}
	default:
		return fmt.Errorf("config: sandbox.mode must be docker|kubernetes|firecracker|local|none")
	}
	switch c.Sandbox.Network {
	case "none":
	case "bridge":
		if c.Sandbox.Mode == "firecracker" {
			return fmt.Errorf("config: sandbox.firecracker supports network none or proxy (VMs get no network device)")
		}
	case "proxy":
		if err := c.Sandbox.Egress.validate(c.Sandbox.Mode); err != nil {
			return err
		}
	default:
		return fmt.Errorf("config: sandbox.network must be none|bridge|proxy")
	}
	if c.Scheduler.MinInterval < time.Minute || c.Scheduler.PollInterval < time.Second {
		return fmt.Errorf("config: scheduler.min_interval must be >= 1m and poll_interval >= 1s")
	}
	if c.Library.MaxFileBytes < 0 || c.Library.MaxItems < 0 {
		return fmt.Errorf("config: library limits must be positive")
	}
	for _, t := range c.Templates {
		if t.Name == "" || t.Prompt == "" {
			return fmt.Errorf("config: templates need a name and a prompt")
		}
	}
	if (c.Server.TLSCertFile == "") != (c.Server.TLSKeyFile == "") {
		return fmt.Errorf("config: tls_cert_file and tls_key_file must be set together")
	}
	providers := map[string]bool{}
	for _, p := range c.Providers {
		if p.Name == "" || p.Type == "" {
			return fmt.Errorf("config: provider needs name and type")
		}
		if providers[p.Name] {
			return fmt.Errorf("config: duplicate provider %q", p.Name)
		}
		if err := c.validateProvider(p); err != nil {
			return err
		}
		providers[p.Name] = true
	}
	aliases := map[string]bool{}
	ptype := map[string]string{}
	for _, p := range c.Providers {
		ptype[p.Name] = p.Type
	}
	for _, m := range c.Models {
		if !providers[m.Provider] {
			return fmt.Errorf("config: model %q references unknown provider %q", m.Alias, m.Provider)
		}
		if aliases[m.Alias] {
			return fmt.Errorf("config: duplicate model alias %q", m.Alias)
		}
		aliases[m.Alias] = true
		for _, r := range m.AllowedRoles {
			if !validRoles[r] {
				return fmt.Errorf("config: model %q: unknown role %q", m.Alias, r)
			}
		}
		if err := validateEfforts(m, ptype[m.Provider]); err != nil {
			return err
		}
		if err := validateAttachments(m, ptype[m.Provider]); err != nil {
			return err
		}
	}
	if err := c.validateFallbacks(); err != nil {
		return err
	}
	for _, o := range c.Auth.OIDC {
		if o.Name == "" || o.Issuer == "" || o.ClientID == "" {
			return fmt.Errorf("config: oidc provider needs name, issuer, client_id")
		}
		if !strings.HasPrefix(o.Issuer, "https://") {
			return fmt.Errorf("config: oidc issuer %q must be https", o.Issuer)
		}
		if o.DefaultRole != "" && !validRoles[o.DefaultRole] {
			return fmt.Errorf("config: oidc %q: unknown default_role %q", o.Name, o.DefaultRole)
		}
		for g, r := range o.RoleMapping {
			if !validRoles[r] {
				return fmt.Errorf("config: oidc %q: group %q maps to unknown role %q", o.Name, g, r)
			}
		}
	}
	if sc := c.SCIM; sc.Enabled {
		if sc.TokenEnv == "" {
			return fmt.Errorf("config: scim.enabled needs scim.token_env")
		}
		if len(Secret(sc.TokenEnv)) < 32 {
			return errors.New("config: the variable named by scim.token_env must hold a token of at least 32 characters")
		}
	}
	if !validRoles[c.SCIM.DefaultRole] {
		return fmt.Errorf("config: scim.default_role %q is not a role", c.SCIM.DefaultRole)
	}
	for g, r := range c.SCIM.RoleMapping {
		if !validRoles[r] {
			return fmt.Errorf("config: scim.role_mapping: group %q maps to unknown role %q", g, r)
		}
	}
	if len(c.Auth.OIDC) > 0 && c.Server.PublicURL == "" {
		return fmt.Errorf("config: server.public_url is required for OIDC redirects")
	}
	if err := c.validateMFA(); err != nil {
		return err
	}
	if err := c.validateMCP(); err != nil {
		return err
	}
	if err := c.validateMail(); err != nil {
		return err
	}
	for _, r := range c.Policy.Rules {
		switch r.Decision {
		case "allow", "ask", "deny":
		default:
			return fmt.Errorf("config: policy rule for %q has invalid decision %q", r.Tool, r.Decision)
		}
		if r.Match != "" {
			if _, err := regexp.Compile(r.Match); err != nil {
				return fmt.Errorf("config: policy rule for %q: bad regex: %w", r.Tool, err)
			}
		}
	}
	switch c.Policy.Default {
	case "allow", "ask", "deny":
	default:
		return fmt.Errorf("config: policy.default must be allow|ask|deny")
	}
	return nil
}

// validateEnvNames checks that every *_env field holds an environment
// variable name. A common mistake is pasting the secret itself; the error
// names the field but never echoes the value, so the secret stays out of logs.
func (c *Config) validateEnvNames() error {
	check := func(field, v string) error {
		if v != "" && !envName.MatchString(v) {
			return fmt.Errorf("config: %s must name an environment variable (letters, digits, underscore), not hold the secret itself", field)
		}
		return nil
	}
	if err := check("auth.token_pepper_env", c.Auth.TokenPepperEnv); err != nil {
		return err
	}
	if err := check("rate_limit.redis_url_env", c.RateLimit.RedisURLEnv); err != nil {
		return err
	}
	if err := check("scim.token_env", c.SCIM.TokenEnv); err != nil {
		return err
	}
	if err := check("sandbox.kubernetes.token_env", c.Sandbox.Kubernetes.TokenEnv); err != nil {
		return err
	}
	for i, p := range c.Providers {
		if err := check(fmt.Sprintf("providers[%d].api_key_env", i), p.APIKeyEnv); err != nil {
			return err
		}
	}
	for i, o := range c.Auth.OIDC {
		if err := check(fmt.Sprintf("auth.oidc[%d].client_secret_env", i), o.ClientSecretEnv); err != nil {
			return err
		}
	}
	if err := check("mail.password_env", c.Mail.PasswordEnv); err != nil {
		return err
	}
	if err := check("encryption.key_env", c.Encryption.KeyEnv); err != nil {
		return err
	}
	if err := check("metrics.token_env", c.Metrics.TokenEnv); err != nil {
		return err
	}
	e := c.Encryption
	if len(e.PreviousKeyEnvs) > 0 && e.KeyEnv == "" {
		return fmt.Errorf("config: encryption.previous_key_envs requires encryption.key_env")
	}
	if len(e.PreviousKeyEnvs) > 16 {
		return fmt.Errorf("config: encryption.previous_key_envs allows at most 16 entries")
	}
	for i, n := range e.PreviousKeyEnvs {
		if n == "" {
			return fmt.Errorf("config: encryption.previous_key_envs[%d] is empty", i)
		}
		if err := check(fmt.Sprintf("encryption.previous_key_envs[%d]", i), n); err != nil {
			return err
		}
		if n == e.KeyEnv || slices.Contains(e.PreviousKeyEnvs[:i], n) {
			return fmt.Errorf("config: encryption.previous_key_envs[%d] repeats %s", i, n)
		}
	}
	return nil
}

// validateMetrics checks the metrics listener and model prices. A metrics
// address reachable from other hosts must be protected by a token.
func (c *Config) validateMetrics() error {
	m := c.Metrics
	if m.Enabled {
		host, _, err := net.SplitHostPort(m.Addr)
		if err != nil {
			return fmt.Errorf("config: metrics.addr must be host:port: %w", err)
		}
		if m.Addr == c.Server.Addr {
			return fmt.Errorf("config: metrics.addr must differ from server.addr")
		}
		ip := net.ParseIP(host)
		loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
		if !loopback && m.TokenEnv == "" {
			return fmt.Errorf("config: metrics.addr %q is reachable from other hosts; set metrics.token_env or listen on 127.0.0.1", m.Addr)
		}
		if m.TokenEnv != "" && len(Secret(m.TokenEnv)) < 16 {
			return errors.New("config: the variable named by metrics.token_env must hold a token of at least 16 characters")
		}
	}
	r := c.Retention
	if r.DeletionGraceDays < 1 || r.DeletionGraceDays > 365 {
		return fmt.Errorf("config: retention.deletion_grace_days must be between 1 and 365")
	}
	for name, d := range map[string]int{"chat_days": r.ChatDays, "session_days": r.SessionDays, "usage_days": r.UsageDays, "audit_days": r.AuditDays} {
		if d < 0 || d > 36500 {
			return fmt.Errorf("config: retention.%s must be between 0 (keep) and 36500", name)
		}
	}
	if r.AuditDays > 0 && r.AuditDays < 30 {
		return fmt.Errorf("config: retention.audit_days must be 0 (keep) or at least 30")
	}
	if r.Interval < time.Minute || r.Interval > 24*time.Hour {
		return fmt.Errorf("config: retention.interval must be between 1m and 24h")
	}
	if len(c.Usage.Currency) > 8 || strings.ContainsFunc(c.Usage.Currency, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("config: usage.currency must be a short label such as USD")
	}
	for _, mc := range c.Models {
		if err := checkPrice(fmt.Sprintf("models %q", mc.Alias), mc.Price); err != nil {
			return err
		}
	}
	return nil
}

// checkPrice validates a price; field names it in the error.
func checkPrice(field string, p *Price) error {
	if p == nil {
		return nil
	}
	vals := []float64{p.Input, p.Output}
	if p.CacheRead != nil {
		vals = append(vals, *p.CacheRead)
	}
	if p.CacheWrite != nil {
		vals = append(vals, *p.CacheWrite)
	}
	for _, v := range vals {
		if v < 0 || v > 1e6 || v != v {
			return fmt.Errorf("config: %s: price values must be between 0 and 1000000 per million tokens", field)
		}
	}
	return nil
}

// Secret reads an env var named by a *_env field.
func Secret(envName string) string {
	if envName == "" {
		return ""
	}
	return os.Getenv(envName)
}

var (
	mcpName    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	envName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	headerName = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_|~-]{1,64}$`)
)

func (c *Config) validateMCP() error {
	seen := map[string]bool{}
	for _, m := range c.MCPServers {
		if !mcpName.MatchString(m.Name) || strings.Contains(m.Name, "__") {
			return fmt.Errorf("config: mcp server name %q must match [a-z0-9_-]{1,32} without \"__\"", m.Name)
		}
		if seen[m.Name] {
			return fmt.Errorf("config: duplicate mcp server %q", m.Name)
		}
		seen[m.Name] = true
		bad := func(f string, a ...any) error {
			return fmt.Errorf("config: mcp server %q: "+f, append([]any{m.Name}, a...)...)
		}
		for _, r := range m.AllowedRoles {
			if !validRoles[r] {
				return bad("unknown role %q", r)
			}
		}
		if m.Timeout < time.Second || m.Timeout > time.Hour {
			return bad("timeout must be between 1s and 1h")
		}
		switch m.Transport {
		case "http":
			u, err := url.Parse(m.URL)
			if err != nil || u.Host == "" {
				return bad("invalid url")
			}
			if u.User != nil {
				return bad("put credentials in headers_env, not the url")
			}
			if u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Hostname())) {
				return bad("url must be https (plain http only on loopback)")
			}
			for h, e := range m.HeadersEnv {
				if !headerName.MatchString(h) || !envName.MatchString(e) {
					return bad("invalid headers_env entry %q", h)
				}
			}
			if len(m.Command) > 0 || m.Image != "" || len(m.EnvFrom) > 0 {
				return bad("command, image and env_from are for stdio servers")
			}
		case "stdio":
			if len(m.Command) == 0 || m.Command[0] == "" {
				return bad("stdio needs command")
			}
			if m.Image == "" && !m.AllowUnsandboxed {
				return bad("stdio servers run in a container: set image (or allow_unsandboxed for development)")
			}
			if m.Network != "none" && m.Network != "bridge" {
				return bad("network must be none|bridge")
			}
			for k, e := range m.EnvFrom {
				if !envName.MatchString(k) || !envName.MatchString(e) {
					return bad("invalid env_from entry %q", k)
				}
			}
			if m.URL != "" || len(m.HeadersEnv) > 0 {
				return bad("url and headers_env are for http servers")
			}
		default:
			return bad("transport must be http|stdio")
		}
	}
	return nil
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (e Egress) validate(mode string) error {
	if mode != "docker" && mode != "kubernetes" && mode != "firecracker" {
		return fmt.Errorf("config: sandbox.network: proxy needs sandbox.mode docker, kubernetes or firecracker")
	}
	if len(e.AllowedHosts) == 0 {
		return fmt.Errorf("config: sandbox.network: proxy needs sandbox.egress.allowed_hosts")
	}
	if len(e.AllowedHosts) > 500 {
		return fmt.Errorf("config: sandbox.egress.allowed_hosts: at most 500 entries")
	}
	for _, h := range e.AllowedHosts {
		if err := egress.ValidPattern(h); err != nil {
			return fmt.Errorf("config: sandbox.egress.allowed_hosts: %w", err)
		}
	}
	for _, p := range e.AllowedPorts {
		if p < 1 || p > 65535 {
			return fmt.Errorf("config: sandbox.egress.allowed_ports: invalid port %d", p)
		}
	}
	if e.MaxConnections < 1 {
		return fmt.Errorf("config: sandbox.egress.max_connections must be positive")
	}
	if mode == "firecracker" {
		return nil // served over each VM's vsock: no listener or address
	}
	if _, _, err := net.SplitHostPort(e.Listen); err != nil {
		return fmt.Errorf("config: sandbox.egress.listen: %w", err)
	}
	host, port, err := net.SplitHostPort(e.ProxyAddress)
	if err != nil || host == "" || port == "" {
		return fmt.Errorf("config: sandbox.egress.proxy_address must be host:port")
	}
	return nil
}

func validateWebSearch(w ChatWebSearch) error {
	bad := func(msg string) error { return fmt.Errorf("config: chat.web_search: %s", msg) }
	if w.MaxResults < 1 || w.MaxResults > 20 || w.Timeout < 0 {
		return bad("max_results must be 1-20 and timeout positive")
	}
	if n := w.PagesToRead(); n < 0 || n > 5 {
		return bad("read_pages must be 0-5")
	}
	switch w.Provider {
	case "":
		return nil
	case "searxng":
		u, err := url.Parse(w.URL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return bad("searxng needs url, the http(s) address of your SearXNG server")
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return bad("url must not hold credentials, a query or a fragment (use api_key_env for a key)")
		}
		if u.Scheme == "http" && !loopbackHost(u.Hostname()) && !w.AllowInsecureHTTP {
			return bad("url must be https (plain http only on loopback, or with allow_insecure_http on a trusted network)")
		}
	case "brave", "tavily":
		if w.URL != "" || w.AllowInsecureHTTP {
			return bad(w.Provider + " uses its own https endpoint: remove url and allow_insecure_http")
		}
		if w.APIKeyEnv == "" {
			return bad(w.Provider + " needs api_key_env, the env var holding its API key")
		}
	default:
		return bad("provider must be searxng, brave or tavily")
	}
	return nil
}

func (c *Config) validateChat() error {
	ch := c.Chat
	if ch.MaxToolRounds < 1 || ch.MaxToolRounds > 50 {
		return fmt.Errorf("config: chat.max_tool_rounds must be 1-50")
	}
	if ch.MaxMessageChars < 1 || ch.RunTimeout < 0 {
		return fmt.Errorf("config: chat.max_message_chars and chat.run_timeout must be positive")
	}
	if ch.MCPApprovalTimeout < 10*time.Second || ch.MCPApprovalTimeout > ch.RunTimeout {
		return fmt.Errorf("config: chat.mcp_approval_timeout must be at least 10s and at most chat.run_timeout")
	}
	if a := ch.Attachments; a.MaxBytes < 1 || a.MaxBytes > 100<<20 || a.MaxPerMessage < 1 || a.MaxPerMessage > 20 {
		return fmt.Errorf("config: chat.attachments.max_bytes must be 1 byte to 100 MiB and max_per_message 1-20")
	}
	w := ch.WebFetch
	if w.MaxBytes < 1 || w.MaxBytes > 50<<20 || w.MaxChars < 1 || w.Timeout < 0 {
		return fmt.Errorf("config: chat.web_fetch.max_bytes must be 1 byte to 50 MiB, max_chars and timeout positive")
	}
	if len(w.AllowedHosts) > 500 {
		return fmt.Errorf("config: chat.web_fetch.allowed_hosts has more than 500 entries")
	}
	for _, h := range w.AllowedHosts {
		if err := egress.ValidPattern(h); err != nil {
			return fmt.Errorf("config: chat.web_fetch.allowed_hosts: %w", err)
		}
	}
	if m := ch.Memory; m.MaxItems < 1 || m.MaxChars < 1 || m.MaxChars > 10000 {
		return fmt.Errorf("config: chat.memory.max_items must be positive and max_chars 1-10000")
	}
	if p := ch.Projects; p.MaxProjects < 1 || p.MaxFiles < 1 || p.MaxTotalBytes < 1 {
		return fmt.Errorf("config: chat.projects limits must be positive")
	}
	if a := ch.Artifacts; a.MaxBytes < 1 || a.MaxBytes > 2<<20 || a.MaxPerChat < 1 || a.MaxPerChat > 500 || a.MaxVersions < 1 || a.MaxVersions > 500 {
		return fmt.Errorf("config: chat.artifacts.max_bytes must be 1 to 2 MiB, max_per_chat and max_versions 1-500")
	}
	if a := ch.Artifacts; a.PDFPageSize != "a4" && a.PDFPageSize != "letter" {
		return fmt.Errorf("config: chat.artifacts.pdf_page_size must be a4 or letter")
	}
	if a := ch.Artifacts; a.Converters < 1 || a.Converters > 64 {
		return fmt.Errorf("config: chat.artifacts.converters must be 1-64")
	}
	if err := validateWebSearch(ch.WebSearch); err != nil {
		return err
	}
	v := ch.Vision
	if v.MaxPages < 1 || v.MaxPages > 200 || v.Timeout < 0 {
		return fmt.Errorf("config: chat.vision.max_pages must be 1-200 and timeout positive")
	}
	if v.Model != "" {
		ptype := map[string]string{}
		for _, p := range c.Providers {
			ptype[p.Name] = p.Type
		}
		i := slices.IndexFunc(c.Models, func(m ModelConfig) bool { return m.Alias == v.Model })
		if i < 0 {
			return fmt.Errorf("config: chat.vision.model %q is not a configured model alias", v.Model)
		}
		if m := c.Models[i]; !slices.Contains(ModelAttachments(m, ptype[m.Provider]), "image") {
			return fmt.Errorf("config: chat.vision.model %q doesn't take images; set attachments: [image] on it if it is a vision model", v.Model)
		}
	}
	return nil
}

var guardActions = []string{"", "off", "warn", "mask", "block"}

// validateGuard checks the sensitive-data policy; the guard package
// compiles the same patterns at startup.
func (c *Config) validateGuard() error {
	g := c.Guard
	if !slices.Contains(guardActions, g.Secrets) {
		return fmt.Errorf("config: guard.secrets must be off, warn, mask or block")
	}
	if len(g.Patterns) > 100 {
		return fmt.Errorf("config: guard.patterns: at most 100")
	}
	names := map[string]bool{}
	for i, p := range g.Patterns {
		if strings.TrimSpace(p.Name) == "" || len(p.Name) > 64 || names[p.Name] {
			return fmt.Errorf("config: guard.patterns[%d].name must be 1-64 characters and unique", i)
		}
		names[p.Name] = true
		if !slices.Contains(guardActions, p.Action) {
			return fmt.Errorf("config: guard.patterns[%d].action must be off, warn, mask or block", i)
		}
		if (p.Regex == "") == (len(p.Keywords) == 0) {
			return fmt.Errorf("config: guard.patterns[%d]: set regex or keywords, not both", i)
		}
		if p.Regex != "" {
			re, err := regexp.Compile(p.Regex)
			if err != nil || len(p.Regex) > 1000 {
				return fmt.Errorf("config: guard.patterns[%d].regex must be a valid RE2 expression of at most 1000 characters", i)
			}
			if re.MatchString("") {
				return fmt.Errorf("config: guard.patterns[%d].regex must not match empty text", i)
			}
		}
		if len(p.Keywords) > 100 {
			return fmt.Errorf("config: guard.patterns[%d]: at most 100 keywords", i)
		}
		for _, k := range p.Keywords {
			if k = strings.TrimSpace(k); k == "" || len(k) > 200 {
				return fmt.Errorf("config: guard.patterns[%d].keywords must be 1-200 characters", i)
			}
		}
	}
	return nil
}

func (c *Config) validateEmbeddings() error {
	e := c.Embeddings
	if !e.On() {
		return nil
	}
	var ptype string
	for _, p := range c.Providers {
		if p.Name == e.Provider {
			ptype = p.Type
		}
	}
	switch {
	case ptype == "":
		return fmt.Errorf("config: embeddings.provider %q is not a configured provider", e.Provider)
	case !EmbeddingProviderType(ptype):
		return fmt.Errorf("config: embeddings.provider %q: type %s has no embeddings API (use openai, a local preset, ollama, bedrock or vertex)", e.Provider, ptype)
	case strings.TrimSpace(e.Model) == "" || len(e.Model) > 256:
		return errors.New("config: embeddings.model is required (at most 256 characters)")
	case e.Dimensions < 0 || e.Dimensions > 8192:
		return errors.New("config: embeddings.dimensions must be 0-8192")
	case len(e.QueryPrefix) > 100 || len(e.DocumentPrefix) > 100:
		return errors.New("config: embeddings.query_prefix and document_prefix: at most 100 bytes")
	case e.BatchSize < 1 || e.BatchSize > 256:
		return errors.New("config: embeddings.batch_size must be 1-256")
	case e.MaxChunks < 1 || e.MaxChunks > 5000:
		return errors.New("config: embeddings.max_chunks must be 1-5000")
	case e.Timeout < time.Second || e.Timeout > 10*time.Minute:
		return errors.New("config: embeddings.timeout must be 1s-10m")
	case e.IndexInterval < 10*time.Second || e.IndexInterval > time.Hour:
		return errors.New("config: embeddings.index_interval must be 10s-1h")
	}
	for _, r := range e.AllowedRoles {
		if !validRoles[r] {
			return fmt.Errorf("config: embeddings.allowed_roles: unknown role %q", r)
		}
	}
	return nil
}

func (c *Config) validateSubagents() error {
	sa := c.Agent.Subagents
	switch {
	case sa.MaxParallel < 1 || sa.MaxParallel > 16:
		return errors.New("agent.subagents.max_parallel must be 1-16")
	case sa.MaxPerRun < 1 || sa.MaxPerRun > 200:
		return errors.New("agent.subagents.max_per_run must be 1-200")
	case sa.MaxIterations < 1 || sa.MaxIterations > 500:
		return errors.New("agent.subagents.max_iterations must be 1-500")
	case sa.Timeout < 10*time.Second || sa.Timeout > 24*time.Hour:
		return errors.New("agent.subagents.timeout must be 10s-24h")
	case len(sa.Definitions) > 50:
		return errors.New("agent.subagents.definitions: at most 50")
	}
	known := func(alias string) bool {
		for _, m := range c.Models {
			if m.Alias == alias {
				return true
			}
		}
		return false
	}
	seen := map[string]bool{}
	for _, d := range sa.Definitions {
		if msg := ValidateSubagent(d, known); msg != "" {
			return errors.New("agent.subagents.definitions: " + msg)
		}
		if seen[d.Name] {
			return errors.New("agent.subagents.definitions: duplicate name " + d.Name)
		}
		seen[d.Name] = true
	}
	return nil
}

// validateFallbacks checks models[].fallbacks: known, distinct models, never
// the model itself, usable by every role the model is, and, for a model on
// a local provider, local too unless fallback_to_cloud is set.
func (c *Config) validateFallbacks() error {
	models := map[string]ModelConfig{}
	for _, m := range c.Models {
		models[m.Alias] = m
	}
	local := map[string]bool{}
	for _, p := range c.Providers {
		local[p.Name] = p.IsLocal()
	}
	for _, m := range c.Models {
		if len(m.Fallbacks) > 5 {
			return fmt.Errorf("config: model %q: at most 5 fallbacks", m.Alias)
		}
		seen := map[string]bool{}
		for _, f := range m.Fallbacks {
			fb, ok := models[f]
			switch {
			case !ok:
				return fmt.Errorf("config: model %q: fallback %q is not a model alias", m.Alias, f)
			case f == m.Alias:
				return fmt.Errorf("config: model %q can't fall back to itself", m.Alias)
			case seen[f]:
				return fmt.Errorf("config: model %q: fallback %q is listed twice", m.Alias, f)
			}
			seen[f] = true
			if len(fb.AllowedRoles) > 0 {
				if len(m.AllowedRoles) == 0 {
					return fmt.Errorf("config: model %q: fallback %q is limited to roles %v, but %q is open to every role", m.Alias, f, fb.AllowedRoles, m.Alias)
				}
				for _, r := range m.AllowedRoles {
					if !slices.Contains(fb.AllowedRoles, r) {
						return fmt.Errorf("config: model %q: fallback %q isn't allowed for role %q", m.Alias, f, r)
					}
				}
			}
			if local[m.Provider] && !local[fb.Provider] && !m.FallbackToCloud {
				return fmt.Errorf("config: model %q runs on a local provider and fallback %q on a cloud one; set fallback_to_cloud: true on %q to allow that", m.Alias, f, m.Alias)
			}
		}
	}
	return nil
}
