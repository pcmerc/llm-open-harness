package config

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Audit configures where audit events are streamed besides the database.
type Audit struct {
	// Streams receive every audit entry, in order, at least once. An entry
	// is kept in the database (despite retention.audit_days) until every
	// stream has it.
	Streams []AuditStream `yaml:"streams"`
}

// AuditStream is one destination for audit events.
type AuditStream struct {
	// Name identifies the stream; its delivery position is stored under
	// it, so renaming a stream starts it over.
	Name string `yaml:"name"`
	// Type: webhook (default), syslog, file or stdout.
	Type string `yaml:"type"`

	// webhook: URL receives POSTs (https, or http to loopback only).
	URL string `yaml:"url"`
	// Format: json (default: {"events": [...]}), ndjson or splunk (HEC).
	Format string `yaml:"format"`
	// TokenEnv names the env var holding a token sent in TokenHeader
	// (default Authorization) after TokenPrefix (default Bearer for
	// Authorization, none otherwise; e.g. Splunk).
	TokenEnv    string `yaml:"token_env"`
	TokenHeader string `yaml:"token_header"`
	TokenPrefix string `yaml:"token_prefix"`
	// SecretEnv names the env var holding a key that signs each request:
	// X-Harness-Signature: sha256=HMAC(key, timestamp + "." + body).
	SecretEnv string `yaml:"secret_env"`

	// syslog: Address is host:port of an RFC 5425 (TLS) receiver. Plain
	// TCP is allowed only to a loopback address with insecure_tcp.
	Address     string `yaml:"address"`
	InsecureTCP bool   `yaml:"insecure_tcp"`
	Facility    string `yaml:"facility"` // default local0
	AppName     string `yaml:"app_name"` // default harness

	// TLS for webhook and syslog: CAFile adds trusted roots; CertFile and
	// KeyFile give a client certificate.
	CAFile   string `yaml:"ca_file"`
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`

	// file: Path receives one JSON event per line, rotated at MaxSizeMB
	// (default 100) keeping MaxFiles old files (default 5).
	Path      string `yaml:"path"`
	MaxSizeMB int    `yaml:"max_size_mb"`
	MaxFiles  int    `yaml:"max_files"`

	// BatchSize is the most events per delivery (default 100).
	BatchSize int `yaml:"batch_size"`
	// Timeout per delivery (default 10s).
	Timeout time.Duration `yaml:"timeout"`
	// Backfill sends the entries already in the database when the stream
	// is first configured; otherwise it starts with new entries.
	Backfill bool `yaml:"backfill"`
}

// Backup configures encrypted backups.
type Backup struct {
	// KeyEnv names the env var holding the 32-byte backup key (64 hex
	// characters or base64). Backups are off unless it is set.
	KeyEnv string `yaml:"key_env"`
	// Dir stores backups in a directory, or S3 in a bucket (one of them).
	Dir string   `yaml:"dir"`
	S3  BackupS3 `yaml:"s3"`
	// Schedule is a cron expression in UTC; empty means on demand only.
	Schedule string `yaml:"schedule"`
	// IncludeWorkspaces adds coding-session workspaces.
	IncludeWorkspaces bool `yaml:"include_workspaces"`
	// KeepLast and KeepDays prune old backups (0 = no limit); the newest
	// backup is never pruned.
	KeepLast int `yaml:"keep_last"`
	KeepDays int `yaml:"keep_days"`
}

// Enabled reports whether backups are configured.
func (b Backup) Enabled() bool { return b.KeyEnv != "" }

// BackupS3 is an S3-compatible bucket.
type BackupS3 struct {
	Bucket string `yaml:"bucket"`
	Prefix string `yaml:"prefix"`
	Region string `yaml:"region"`
	// Endpoint for other S3-compatible services (https; http only to
	// loopback). Default: AWS for the region.
	Endpoint  string `yaml:"endpoint"`
	PathStyle bool   `yaml:"path_style"`
	// Credentials, by env var name.
	AccessKeyEnv    string `yaml:"access_key_env"`
	SecretKeyEnv    string `yaml:"secret_key_env"`
	SessionTokenEnv string `yaml:"session_token_env"`
}

var streamName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

var syslogFacilities = []string{"kern", "user", "mail", "daemon", "auth", "syslog", "lpr", "news", "uucp", "cron", "authpriv",
	"ftp", "ntp", "audit", "alert", "clock", "local0", "local1", "local2", "local3", "local4", "local5", "local6", "local7"}

// SyslogFacility is the RFC 5424 number of a facility name.
func SyslogFacility(name string) int { return slices.Index(syslogFacilities, name) }

func (c *Config) defaultStreams() {
	for i := range c.Audit.Streams {
		s := &c.Audit.Streams[i]
		if s.Type == "" {
			s.Type = "webhook"
		}
		if s.Format == "" && s.Type == "webhook" {
			s.Format = "json"
		}
		if s.TokenHeader == "" {
			s.TokenHeader = "Authorization"
			if s.TokenPrefix == "" {
				s.TokenPrefix = "Bearer"
			}
		}
		if s.Facility == "" {
			s.Facility = "local0"
		}
		if s.AppName == "" {
			s.AppName = "harness"
		}
		if s.MaxSizeMB == 0 {
			s.MaxSizeMB = 100
		}
		if s.MaxFiles == 0 {
			s.MaxFiles = 5
		}
		if s.BatchSize == 0 {
			s.BatchSize = 100
		}
		if s.Timeout == 0 {
			s.Timeout = 10 * time.Second
		}
	}
	if c.Backup.S3.Bucket != "" && c.Backup.S3.Region == "" {
		c.Backup.S3.Region = "us-east-1"
	}
}

var tokenHeaderName = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

func (c *Config) validateStreams() error {
	seen := map[string]bool{}
	for i, s := range c.Audit.Streams {
		where := fmt.Sprintf("audit.streams[%d]", i)
		if !streamName.MatchString(s.Name) {
			return fmt.Errorf("config: %s.name must be 1-32 lowercase letters, digits, _ or -", where)
		}
		if seen[s.Name] {
			return fmt.Errorf("config: %s.name %q is used twice", where, s.Name)
		}
		seen[s.Name] = true
		for f, v := range map[string]string{"token_env": s.TokenEnv, "secret_env": s.SecretEnv} {
			if v != "" && !envName.MatchString(v) {
				return fmt.Errorf("config: %s.%s must name an environment variable, not hold the secret itself", where, f)
			}
		}
		if s.BatchSize < 1 || s.BatchSize > 1000 {
			return fmt.Errorf("config: %s.batch_size must be 1 to 1000", where)
		}
		if s.Timeout < time.Second || s.Timeout > 5*time.Minute {
			return fmt.Errorf("config: %s.timeout must be 1s to 5m", where)
		}
		if (s.CertFile == "") != (s.KeyFile == "") {
			return fmt.Errorf("config: %s needs both cert_file and key_file, or neither", where)
		}
		switch s.Type {
		case "webhook":
			u, err := url.Parse(s.URL)
			if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
				return fmt.Errorf("config: %s.url must be an http(s) URL without credentials", where)
			}
			if u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())) {
				return fmt.Errorf("config: %s.url must use https (http only to a loopback address)", where)
			}
			if !slices.Contains([]string{"json", "ndjson", "splunk"}, s.Format) {
				return fmt.Errorf("config: %s.format must be json, ndjson or splunk", where)
			}
			if !tokenHeaderName.MatchString(s.TokenHeader) || strings.ContainsAny(s.TokenPrefix, "\r\n") || len(s.TokenPrefix) > 32 {
				return fmt.Errorf("config: %s.token_header or token_prefix is not valid", where)
			}
		case "syslog":
			host, port, err := net.SplitHostPort(s.Address)
			if err != nil || host == "" || port == "" {
				return fmt.Errorf("config: %s.address must be host:port", where)
			}
			if s.InsecureTCP && !loopbackHost(host) {
				return fmt.Errorf("config: %s.insecure_tcp is only allowed to a loopback address; use TLS", where)
			}
			if SyslogFacility(s.Facility) < 0 {
				return fmt.Errorf("config: %s.facility %q is not a syslog facility", where, s.Facility)
			}
			if len(s.AppName) > 48 || strings.ContainsAny(s.AppName, " \t\r\n") {
				return fmt.Errorf("config: %s.app_name must be at most 48 characters without spaces", where)
			}
		case "file":
			if s.Path == "" || !filepath.IsAbs(s.Path) {
				return fmt.Errorf("config: %s.path must be an absolute file path", where)
			}
			if s.MaxSizeMB < 1 || s.MaxFiles < 1 || s.MaxFiles > 100 {
				return fmt.Errorf("config: %s needs max_size_mb >= 1 and max_files 1 to 100", where)
			}
		case "stdout":
		default:
			return fmt.Errorf("config: %s.type must be webhook, syslog, file or stdout", where)
		}
	}
	return nil
}

func (c *Config) validateBackup() error {
	b := c.Backup
	if !b.Enabled() {
		if b.Dir != "" || b.S3.Bucket != "" || b.Schedule != "" {
			return fmt.Errorf("config: backup needs backup.key_env (backups are always encrypted)")
		}
		return nil
	}
	if !envName.MatchString(b.KeyEnv) {
		return fmt.Errorf("config: backup.key_env must name an environment variable, not hold the key itself")
	}
	if b.KeyEnv == c.Encryption.KeyEnv || slices.Contains(c.Encryption.PreviousKeyEnvs, b.KeyEnv) {
		return fmt.Errorf("config: backup.key_env must be its own key, not the data encryption key")
	}
	if (b.Dir == "") == (b.S3.Bucket == "") {
		return fmt.Errorf("config: backup needs exactly one of backup.dir or backup.s3.bucket")
	}
	if b.Dir != "" && !filepath.IsAbs(b.Dir) {
		return fmt.Errorf("config: backup.dir must be an absolute path")
	}
	// backup.schedule is parsed when the server starts (the cron parser
	// lives with the scheduler).
	if b.KeepLast < 0 || b.KeepDays < 0 {
		return fmt.Errorf("config: backup.keep_last and backup.keep_days must not be negative")
	}
	if s := b.S3; s.Bucket != "" {
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`).MatchString(s.Bucket) {
			return fmt.Errorf("config: backup.s3.bucket is not a valid bucket name")
		}
		if strings.Contains(s.Prefix, "..") || strings.HasPrefix(s.Prefix, "/") {
			return fmt.Errorf("config: backup.s3.prefix must be a relative key prefix")
		}
		if !regexp.MustCompile(`^[a-z0-9-]{2,32}$`).MatchString(s.Region) {
			return fmt.Errorf("config: backup.s3.region is not valid")
		}
		if s.Endpoint != "" {
			u, err := url.Parse(s.Endpoint)
			if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
				return fmt.Errorf("config: backup.s3.endpoint must be a scheme and host, like https://s3.example.com")
			}
			if u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())) {
				return fmt.Errorf("config: backup.s3.endpoint must use https (http only to a loopback address)")
			}
		}
		if s.AccessKeyEnv == "" || s.SecretKeyEnv == "" {
			return fmt.Errorf("config: backup.s3 needs access_key_env and secret_key_env")
		}
		for f, v := range map[string]string{"access_key_env": s.AccessKeyEnv, "secret_key_env": s.SecretKeyEnv, "session_token_env": s.SessionTokenEnv} {
			if v != "" && !envName.MatchString(v) {
				return fmt.Errorf("config: backup.s3.%s must name an environment variable", f)
			}
		}
	}
	return nil
}
