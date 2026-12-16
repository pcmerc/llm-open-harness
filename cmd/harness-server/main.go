// Command harness-server runs the multi-user agent harness API.
//
//	harness-server -config harness.yaml                 # serve
//	harness-server -config harness.yaml bootstrap -email admin@example.com
//	                                                    # create an admin + API key (no SSO needed)
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // schedules use IANA time zones even on minimal images

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auditstream"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/backup"
	"github.com/pcmerc/llm-open-harness/internal/changes"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/egress"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/mail"
	"github.com/pcmerc/llm-open-harness/internal/mcp"
	"github.com/pcmerc/llm-open-harness/internal/metrics"
	"github.com/pcmerc/llm-open-harness/internal/office"
	"github.com/pcmerc/llm-open-harness/internal/policy"
	"github.com/pcmerc/llm-open-harness/internal/ratelimit"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/sandbox/fcproto"
	"github.com/pcmerc/llm-open-harness/internal/schedule"
	"github.com/pcmerc/llm-open-harness/internal/seal"
	"github.com/pcmerc/llm-open-harness/internal/server"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
	"github.com/pcmerc/llm-open-harness/internal/version"
)

func main() {
	cfgPath := flag.String("config", "harness.yaml", "path to config file")
	jsonLogs := flag.Bool("json-logs", false, "emit JSON logs")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion || (len(flag.Args()) == 1 && flag.Arg(0) == "version") {
		fmt.Println("harness-server", version.String())
		return
	}

	var h slog.Handler = slog.NewTextHandler(os.Stderr, nil)
	if *jsonLogs {
		h = slog.NewJSONHandler(os.Stderr, nil)
	}
	slog.SetDefault(slog.New(h))

	if args := flag.Args(); len(args) > 0 && args[0] == "healthcheck" {
		// For container health checks in images without a shell or curl.
		if err := healthcheck(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		return
	}
	if args := flag.Args(); len(args) > 0 && args[0] == "egress-relay" {
		// Needs no config, database or secrets: it only forwards TCP.
		if err := relay(args[1:]); err != nil {
			slog.Error("fatal", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*cfgPath, flag.Args()); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(cfgPath string, args []string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	migrateOnly := len(args) > 0 && args[0] == "migrate"
	reencrypt := len(args) > 0 && args[0] == "reencrypt"
	pepper := []byte(os.Getenv(cfg.Auth.TokenPepperEnv))
	if !migrateOnly && len(pepper) < auth.MinPepperBytes {
		// Checked before opening the store so a misconfigured start changes nothing.
		return fmt.Errorf("the variable named by auth.token_pepper_env must hold a secret of at least %d bytes (generate one with: openssl rand -hex 32)",
			auth.MinPepperBytes)
	}
	// Like the pepper, keys are checked before the store opens. A key_env
	// that is set but empty or malformed stops the start: running without
	// it would quietly write new data in plaintext.
	keys, err := cfg.Encryption.Keyring()
	if err != nil {
		return err
	}
	if keys != nil {
		slog.Info("encryption at rest enabled", "key_id", keys.KeyID(), "previous_keys", len(cfg.Encryption.PreviousKeyEnvs))
	}
	// Backups: the key, target and schedule are checked before the store
	// opens, like the other secrets.
	var backupKeys *seal.Keyring
	var backupCron *schedule.Cron
	if cfg.Backup.Enabled() && !migrateOnly {
		if backupKeys, err = backup.NewKeyring(cfg.Backup); err != nil {
			return err
		}
		if cfg.Backup.Schedule != "" {
			if backupCron, err = schedule.ParseCron(cfg.Backup.Schedule); err != nil {
				return fmt.Errorf("backup.schedule: %w", err)
			}
			if gap := backupCron.MinGap(time.Now(), time.UTC); gap < time.Hour {
				return fmt.Errorf("backup.schedule: backups must be at least an hour apart")
			}
		}
	}
	if len(args) > 0 && args[0] == "restore" {
		// Restores into a new, empty database, so it runs before the
		// store opens (and migrates) it.
		return restoreCmd(ctx, cfg, keys, backupKeys, pepper, args[1:])
	}
	st, err := store.Open(ctx, cfg.Database.Driver, cfg.Database.DSN)
	if err != nil {
		return err
	}
	defer st.Close()
	st.Keys = keys
	if migrateOnly {
		slog.Info("migrations applied")
		return nil
	}
	// The audit log's hash chain is keyed from the pepper, so every
	// replica and the CLI compute the same links. Entries written before
	// the chain existed are chained once, oldest first.
	st.AuditKey = store.AuditChainKey(pepper)
	if n, err := st.ChainLegacyAudit(ctx); err != nil {
		return fmt.Errorf("chain existing audit entries: %w", err)
	} else if n > 0 {
		slog.Info("audit log: existing entries added to the hash chain", "entries", n)
	}
	// Baselines live beside the session workspaces, never inside one, so
	// sandboxed commands can't see or alter them.
	tracker := &changes.Tracker{Dir: filepath.Join(cfg.Sandbox.WorkspaceRoot, ".baselines"), Keys: keys}
	if reencrypt {
		return reencryptAll(ctx, st, tracker, cfg.Library.Root)
	}
	tokens, err := auth.NewTokens(st, cfg.Auth.SessionTTL, pepper)
	if err != nil {
		return err
	}
	var backups *backup.Service
	if backupKeys != nil {
		target, err := backup.NewTarget(cfg.Backup)
		if err != nil {
			return err
		}
		backups = &backup.Service{Store: st, Keys: backupKeys, Target: target, DataKeys: keys, PepperCheck: backup.PepperCheck(pepper),
			LibraryRoot: cfg.Library.Root, WorkspaceRoot: cfg.Sandbox.WorkspaceRoot, IncludeWorkspaces: cfg.Backup.IncludeWorkspaces,
			KeepLast: cfg.Backup.KeepLast, KeepDays: cfg.Backup.KeepDays}
	}

	if len(args) > 0 {
		switch args[0] {
		case "bootstrap":
			return bootstrap(ctx, st, tokens, cfg.Auth.APIKeys, args[1:])
		case "audit":
			return auditCmd(ctx, st, args[1:])
		case "backup", "backups":
			return backupCmd(ctx, backups, args)
		default:
			return fmt.Errorf("unknown subcommand %q (bootstrap|migrate|reencrypt|audit|backup|backups|restore|egress-relay)", args[0])
		}
	}

	models, err := registry.Build(ctx, cfg)
	if err != nil {
		return err
	}
	exec, err := sandbox.New(ctx, cfg.Sandbox)
	if err != nil {
		return err
	}
	var allow []string
	if cfg.Tools.HTTPFetch.Enabled {
		allow = cfg.Tools.HTTPFetch.AllowedHosts
	}
	builtins := tools.Builtins(allow)
	if !cfg.Agent.ToolOutputHistory.Enabled() {
		// Nothing is shortened, so there is nothing to read back.
		builtins = slices.DeleteFunc(builtins, func(t tools.Tool) bool { return t.Spec().Name == tools.ReadToolOutputName })
	}
	toolReg := tools.NewRegistry(builtins...)
	mcpMgr, err := mcp.Start(ctx, cfg.MCPServers, mcp.Options{SandboxRuntime: cfg.Sandbox.Runtime})
	if err != nil {
		return err
	}
	defer mcpMgr.Close()
	addMCP := func(ts []tools.Tool) []string {
		var added []string
		for _, t := range ts {
			if !toolReg.Add(t) {
				slog.Warn("mcp tool name already registered; skipped", "tool", t.Spec().Name)
				continue
			}
			added = append(added, t.Spec().Name)
		}
		return added
	}
	addMCP(mcpMgr.Tools())
	// Servers that were down at startup are retried in the background; their
	// tools become available (and are audited) once they connect.
	go mcpMgr.RetryDown(ctx, func(server string, ts []tools.Tool) {
		added := addMCP(ts)
		_ = st.Audit(context.WithoutCancel(ctx), "", "mcp.server_connected", server, "", map[string]any{"tools": added})
	})
	// Placeholders for masked values stay the same across restarts and
	// replicas: their key comes from the token pepper.
	if g := models.Guard(); g != nil {
		g.SetKey(pepper)
	}
	host, _ := os.Hostname()
	runner := &agent.Runner{
		Store: st, Models: models, Tools: toolReg,
		Policy: policy.New(cfg.Policy), Exec: exec, Bus: agent.NewBus(), Cfg: cfg.Agent,
		Sandbox: cfg.Sandbox, Budget: cfg.RateLimit.TokensPerDay, Owner: host + "/" + store.NewID()[:8],
		Changes: tracker,
	}

	var oidc *auth.OIDC
	if len(cfg.Auth.OIDC) > 0 {
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		oidc, err = auth.NewOIDC(dctx, cfg, st, tokens)
		cancel()
		if err != nil {
			return err
		}
	}

	limiter, err := newLimiter(ctx, cfg, st)
	if err != nil {
		return err
	}
	srv := &server.Server{
		Cfg: cfg, Store: st, Tokens: tokens, OIDC: oidc, Runner: runner, Models: models,
		Limiter: limiter,
	}
	if cfg.Chat.Code.Enabled && !cfg.Chat.Disabled {
		// Code execution that was asked for but can't be isolated stops the
		// server, so it is never quietly less safe than configured.
		if srv.CodeExec, err = sandbox.New(ctx, cfg.CodeSandbox()); err != nil {
			return fmt.Errorf("chat.code: %w", err)
		}
		slog.Info("code execution in Chat enabled", "sandbox", srv.CodeExec.Name())
	}
	if p := cfg.Chat.Artifacts.PDFFont; p != "" {
		// A font that can't be used stops the server, so the problem is seen.
		if srv.PDFFont, err = office.LoadFont(p); err != nil {
			return fmt.Errorf("chat.artifacts.pdf_font %s: %w", p, err)
		}
	}
	if cfg.Mail.Enabled() {
		if srv.Mailer, err = startMail(ctx, cfg, st); err != nil {
			return err
		}
	}
	if len(cfg.Audit.Streams) > 0 {
		streamer, err := auditstream.New(st, cfg.Audit.Streams, deploymentHost(cfg, host))
		if err != nil {
			return err
		}
		defer streamer.Close()
		streamer.Owner = runner.Owner
		st.AuditHook = streamer.Wake
		go streamer.Run(ctx)
		slog.Info("audit streaming enabled", "streams", len(cfg.Audit.Streams))
	}
	srv.Backups = backups
	srv.StartBackups(ctx, backupCron)
	if backups != nil {
		slog.Info("backups enabled", "target", backups.Target.String(), "schedule", cfg.Backup.Schedule, "workspaces", cfg.Backup.IncludeWorkspaces)
	}
	srv.StartScheduler(ctx)
	srv.StartJanitor(ctx)
	srv.StartIndexer(ctx)
	var egressSrv *http.Server
	if cfg.Sandbox.Network == "proxy" {
		if egressSrv, err = startEgressProxy(cfg, st, runner, exec, pepper); err != nil {
			return err
		}
	}
	metricsSrv, err := startMetrics(cfg)
	if err != nil {
		return err
	}
	hs := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second, // SSE handler lifts this per-response
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if cfg.Server.TLSCertFile == "" && !isLoopback(cfg.Server.Addr) {
		slog.Warn("serving plaintext HTTP on a non-loopback address; terminate TLS in front of this server")
	}

	errc := make(chan error, 1)
	go func() {
		slog.Info("harness server listening", "version", version.Get().Version, "addr", cfg.Server.Addr, "sandbox", exec.Name(), "db", cfg.Database.Driver, "models", len(models.Models()))
		if cfg.Server.TLSCertFile != "" {
			errc <- hs.ListenAndServeTLS(cfg.Server.TLSCertFile, cfg.Server.TLSKeyFile)
		} else {
			errc <- hs.ListenAndServe()
		}
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = hs.Shutdown(sctx)
	if egressSrv != nil {
		_ = egressSrv.Shutdown(sctx)
	}
	if metricsSrv != nil {
		_ = metricsSrv.Shutdown(sctx)
	}
	srv.Shutdown(sctx)
	return nil
}

// startMetrics serves Prometheus metrics on their own address when
// metrics.enabled is set. It uses the server's TLS certificate when one is
// configured, so a scrape token is not sent in clear text.
func startMetrics(cfg *config.Config) (*http.Server, error) {
	m := cfg.Metrics
	if !m.Enabled {
		return nil, nil
	}
	v := version.Get()
	metrics.BuildInfo.Set(1, v.Version, runtime.Version())
	ln, err := net.Listen("tcp", m.Addr)
	if err != nil {
		return nil, fmt.Errorf("metrics: listen on %s: %w", m.Addr, err)
	}
	ms := &http.Server{
		Handler:           metrics.Handler(config.Secret(m.TokenEnv)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	tlsOn := cfg.Server.TLSCertFile != ""
	go func() {
		var err error
		if tlsOn {
			err = ms.ServeTLS(ln, cfg.Server.TLSCertFile, cfg.Server.TLSKeyFile)
		} else {
			err = ms.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("metrics server stopped", "err", err)
		}
	}()
	slog.Info("metrics listening", "addr", m.Addr, "tls", tlsOn, "token", m.TokenEnv != "")
	if !tlsOn && m.TokenEnv != "" && !isLoopback(m.Addr) {
		slog.Warn("metrics are served over plain HTTP; the scrape token is not encrypted in transit unless TLS is terminated in front")
	}
	return ms, nil
}

// startEgressProxy serves the sandbox egress proxy (sandbox.network: proxy)
// and lets the runner issue grants for it.
func startEgressProxy(cfg *config.Config, st *store.Store, runner *agent.Runner, exec sandbox.Executor, pepper []byte) (*http.Server, error) {
	e := cfg.Sandbox.Egress
	key := egress.DeriveKey(pepper)
	addr := e.ProxyAddress
	if cfg.Sandbox.Mode == "firecracker" {
		addr = fcproto.GuestProxyAddr // the guest agent's relay to the host's vsock socket
	}
	runner.Egress = &egress.Issuer{Key: key, Address: addr, Resolve: cfg.Sandbox.Mode == "kubernetes"}
	p := &egress.Proxy{Key: key, Allowed: e.AllowedHosts, Ports: e.AllowedPorts, MaxConns: e.MaxConnections,
		Audit: func(d egress.Decision) {
			action := "sandbox.egress_allowed"
			detail := map[string]any{"host": d.Host, "port": d.Port}
			if !d.Allowed {
				action = "sandbox.egress_blocked"
				detail["reason"] = d.Reason
			}
			if err := st.Audit(context.Background(), d.Grant.User, action, d.Grant.Session, d.Remote, detail); err != nil {
				slog.Warn("audit egress", "err", err)
			}
		}}
	hs := egress.NewServer(e.Listen, p)
	if fc, ok := exec.(*sandbox.Firecracker); ok {
		// No TCP listener: each VM gets the proxy on its own vsock socket.
		fc.SetEgress(func(ln net.Listener) {
			if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				slog.Warn("sandbox egress proxy (vm)", "err", err)
			}
		})
		slog.Info("sandbox egress proxy serving microVMs over vsock", "hosts", len(e.AllowedHosts))
		return hs, nil
	}
	ln, err := net.Listen("tcp", e.Listen)
	if err != nil {
		return nil, fmt.Errorf("sandbox egress proxy: %w", err)
	}
	go func() {
		if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("sandbox egress proxy stopped", "err", err)
		}
	}()
	slog.Info("sandbox egress proxy listening", "addr", ln.Addr().String(), "proxy_address", e.ProxyAddress, "hosts", len(e.AllowedHosts))
	return hs, nil
}

// healthcheck runs "harness-server healthcheck [-url URL]": it exits 0 when
// the URL answers 200 within the timeout. It reads no config or secrets.
func healthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	target := fs.String("url", "http://127.0.0.1:8080/healthz", "health endpoint to check")
	timeout := fs.Duration("timeout", 5*time.Second, "request timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	u, err := url.Parse(*target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("-url must be an http(s) URL")
	}
	c := &http.Client{Timeout: *timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(u.String())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", u.Redacted(), resp.Status)
	}
	return nil
}

// relay runs "harness-server egress-relay -listen :3128 -to harness:3128".
func relay(args []string) error {
	fs := flag.NewFlagSet("egress-relay", flag.ContinueOnError)
	listen := fs.String("listen", ":3128", "address sandboxes connect to")
	to := fs.String("to", "", "host:port of the harness egress proxy")
	maxConns := fs.Int("max-connections", 1024, "concurrent connections")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, _, err := net.SplitHostPort(*to); err != nil {
		return fmt.Errorf("egress-relay: -to must be host:port")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return egress.Relay(ctx, *listen, *to, *maxConns)
}

func newLimiter(ctx context.Context, cfg *config.Config, st *store.Store) (ratelimit.Limiter, error) {
	l := ratelimit.Limits{RequestsPerMinute: cfg.RateLimit.RequestsPerMinute, Burst: cfg.RateLimit.Burst, MaxConcurrent: cfg.RateLimit.MaxConcurrentRuns}
	switch cfg.RateLimit.Backend {
	case "redis":
		url := config.Secret(cfg.RateLimit.RedisURLEnv)
		if url == "" {
			return nil, errors.New("rate_limit: the variable named by redis_url_env is empty")
		}
		if strings.HasPrefix(url, "redis://") && !isLoopbackURL(url) {
			slog.Warn("redis connection is not TLS (use rediss://)")
		}
		return ratelimit.NewRedis(ctx, url, l)
	case "database":
		return ratelimit.NewDB(st, l), nil
	default:
		if cfg.Database.Driver != "sqlite" {
			slog.Warn("rate_limit.backend=memory with a shared database: limits apply per replica")
		}
		return ratelimit.NewMemory(l), nil
	}
}

func isLoopbackURL(u string) bool {
	return strings.Contains(u, "@127.0.0.1") || strings.Contains(u, "//127.0.0.1") || strings.Contains(u, "localhost")
}

func isLoopback(addr string) bool {
	return strings.HasPrefix(addr, "127.") || strings.HasPrefix(addr, "localhost:") || strings.HasPrefix(addr, "[::1]")
}

func bootstrap(ctx context.Context, st *store.Store, tokens *auth.Tokens, keys config.APIKeys, args []string) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	email := fs.String("email", "", "admin email")
	keyName := fs.String("key-name", "bootstrap", "API key name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e := strings.ToLower(strings.TrimSpace(*email))
	if !strings.Contains(e, "@") {
		return errors.New("bootstrap: -email is required")
	}
	if !keys.RoleAllowed(auth.RoleAdmin) {
		return errors.New("bootstrap: auth.api_keys turns API keys off for admins; sign in with SSO (auth.bootstrap_admin_emails) instead")
	}
	ttl := min(30*24*time.Hour, keys.MaxAge())
	u, err := st.GetUserByEmail(ctx, e)
	switch {
	case errors.Is(err, store.ErrNotFound):
		u = &store.User{Email: e, Name: e, Role: auth.RoleAdmin}
		if err := st.CreateUser(ctx, u); err != nil {
			return err
		}
	case err != nil:
		return err
	case u.Role != auth.RoleAdmin:
		return fmt.Errorf("bootstrap: %s exists with role %s; refusing to escalate", e, u.Role)
	}
	key, rec, err := tokens.IssueAPIKey(ctx, u.ID, *keyName, ttl)
	if err != nil {
		return err
	}
	_ = st.Audit(ctx, u.ID, "apikey.bootstrap", rec.ID, "local", nil)
	fmt.Fprintf(os.Stderr, "Admin %s ready. API key (shown once, expires in %d days):\n", e, int(ttl.Hours()/24))
	fmt.Println(key)
	return nil
}

// reencryptAll seals stored data (database, library files and workspace
// baselines) with the current key: plaintext written before encryption was turned on, and
// data sealed with a previous key. Stop the servers first: baselines are
// rewritten in place.
func reencryptAll(ctx context.Context, st *store.Store, tr *changes.Tracker, libraryRoot string) error {
	if st.Keys == nil {
		return errors.New("reencrypt needs encryption.key_env to be set")
	}
	ds, err := st.Reencrypt(ctx, func(s store.ReencryptStats) {
		slog.Info("reencrypting database", "sessions", s.Sessions, "rows", s.Rows, "rewritten", s.Rewritten)
	})
	if err != nil {
		return err
	}
	slog.Info("database reencrypted", "sessions", ds.Sessions, "rows", ds.Rows, "rewritten", ds.Rewritten, "changed_concurrently", ds.Skipped)
	bs, err := tr.Reencrypt(ctx)
	if err != nil {
		return err
	}
	slog.Info("baselines reencrypted", "baselines", bs.Baselines, "rewritten", bs.Rewritten, "unreadable", bs.Skipped)
	ls, err := server.ReencryptLibrary(ctx, libraryRoot, st.Keys)
	if err != nil {
		return err
	}
	slog.Info("library files reencrypted", "files", ls.Files, "rewritten", ls.Rewritten, "unreadable", ls.Skipped)
	if bs.Skipped > 0 || ls.Skipped > 0 {
		return fmt.Errorf("%d files could not be read with the configured keys; keep the previous keys configured until they are resolved", bs.Skipped+ls.Skipped)
	}
	slog.Info("done; vacuum the database to clear old values from free pages, and expire older backups")
	_ = st.Audit(ctx, "", "data.reencrypted", "", "", map[string]any{
		"key_id": st.Keys.KeyID(), "db_rewritten": ds.Rewritten, "baseline_files_rewritten": bs.Rewritten,
		"library_files_rewritten": ls.Rewritten,
	})
	return nil
}

// startMail turns on the notification outbox and starts this replica's
// sender. Every replica runs one; leases in the outbox keep each email to a
// single sender.
func startMail(ctx context.Context, cfg *config.Config, st *store.Store) (mail.Sender, error) {
	helo := "localhost"
	if u, err := url.Parse(cfg.Server.PublicURL); err == nil && u.Hostname() != "" {
		helo = u.Hostname()
	}
	sender, err := mail.NewSMTP(cfg.Mail, helo)
	if err != nil {
		return nil, err
	}
	kinds := map[string]bool{}
	for _, k := range cfg.Mail.Events {
		kinds[k] = true
	}
	st.Mail = &store.MailPolicy{Kinds: kinds, MaxPerUserHour: cfg.Mail.MaxPerUserHour}
	d := &mail.Dispatcher{Store: st, Sender: sender, BaseURL: cfg.Server.PublicURL, Enabled: cfg.Mail.EventEnabled}
	go d.Run(ctx)
	slog.Info("email notifications enabled", "smtp_host", cfg.Mail.SMTPHost, "smtp_port", cfg.Mail.SMTPPort, "tls", cfg.Mail.TLS, "events", cfg.Mail.Events)
	return sender, nil
}

// deploymentHost names this deployment in streamed audit events: the
// public URL's host, else the machine's name.
func deploymentHost(cfg *config.Config, host string) string {
	if u, err := url.Parse(cfg.Server.PublicURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return host
}

// auditCmd runs "audit verify": it checks the audit log's hash chain,
// prints the result as JSON and exits non-zero if the chain is broken.
func auditCmd(ctx context.Context, st *store.Store, args []string) error {
	if len(args) != 1 || args[0] != "verify" {
		return fmt.Errorf("usage: harness-server audit verify")
	}
	v, err := st.VerifyAudit(ctx)
	if err != nil {
		return err
	}
	detail := map[string]any{"ok": v.OK, "checked": v.Checked, "first_seq": v.FirstSeq, "last_seq": v.LastSeq, "source": "cli"}
	if !v.OK {
		detail["broken_at"], detail["problem"] = v.BrokenAt, v.Problem
	}
	if err := st.Audit(ctx, "", "audit.verified", "", "", detail); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	if !v.OK {
		return fmt.Errorf("audit log: %s", v.Problem)
	}
	return nil
}

// backupCmd runs "backup" (take one now) and "backups" (list stored ones).
func backupCmd(ctx context.Context, svc *backup.Service, args []string) error {
	if svc == nil {
		return errors.New("backups are off: set backup.key_env and backup.dir or backup.s3")
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: harness-server %s", args[0])
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if args[0] == "backups" {
		objs, err := svc.Target.List(ctx)
		if err != nil {
			return err
		}
		return enc.Encode(objs)
	}
	res, err := svc.Run(ctx, "", "")
	if err != nil {
		return err
	}
	return enc.Encode(res)
}

// restoreCmd runs "restore": without -yes it only checks the backup and
// says what it holds; with -yes it restores it into the configured (new,
// empty) database and (empty) library and workspace directories.
func restoreCmd(ctx context.Context, cfg *config.Config, keys, backupKeys *seal.Keyring, pepper []byte, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	name := fs.String("name", "", "backup to restore, as \"harness-server backups\" lists it")
	file := fs.String("file", "", "restore a backup file from this path instead")
	yes := fs.Bool("yes", false, "restore (without it, only check the backup)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if backupKeys == nil {
		return errors.New("set backup.key_env to the key the backup was written with")
	}
	if (*name == "") == (*file == "") {
		return errors.New("usage: harness-server restore -name NAME | -file PATH [-yes]")
	}
	var f backup.File
	var err error
	if *file != "" {
		f, err = backup.OpenFile(*file)
	} else {
		var target backup.Target
		if target, err = backup.NewTarget(cfg.Backup); err == nil {
			f, err = target.Open(ctx, *name)
		}
	}
	if err != nil {
		return err
	}
	defer f.Close()
	hdr, err := backup.ReadHeader(backupKeys, f)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if !*yes {
		enc.Encode(hdr)
		fmt.Fprintln(os.Stderr, "The backup can be read. Run again with -yes to restore it into", cfg.Database.Driver, "and", cfg.Library.Root, "and", cfg.Sandbox.WorkspaceRoot)
		return nil
	}
	r, err := backup.Restore(ctx, backupKeys, f, backup.RestoreOptions{Driver: cfg.Database.Driver, DSN: cfg.Database.DSN,
		LibraryRoot: cfg.Library.Root, WorkspaceRoot: cfg.Sandbox.WorkspaceRoot, DataKeys: keys, PepperCheck: backup.PepperCheck(pepper)})
	if err != nil {
		return fmt.Errorf("restore failed: %w", err)
	}
	defer r.Store.Close()
	r.Store.Keys, r.Store.AuditKey = keys, store.AuditChainKey(pepper)
	if err := r.Store.Audit(ctx, "", "backup.restored", hdr.Name, "", map[string]any{"created_at": hdr.CreatedAt,
		"app_version": hdr.AppVersion, "schema_version": hdr.SchemaVersion, "from_driver": hdr.Driver, "tables": r.Manifest.Tables, "files": r.Manifest.Files}); err != nil {
		return err
	}
	slog.Info("backup restored", "name", hdr.Name, "created_at", hdr.CreatedAt)
	return enc.Encode(r.Manifest)
}
