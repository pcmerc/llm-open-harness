package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// OIDC manages SSO login against one or more identity providers.
type OIDC struct {
	providers map[string]*oidcProvider
	store     *store.Store
	tokens    *Tokens
	bootstrap []string
	// scimTeams: with SCIM on, teams linked to groups follow SCIM, not
	// the groups in sign-ins.
	scimTeams bool
}

type oidcProvider struct {
	cfg      config.OIDCProvider
	verifier *oidc.IDTokenVerifier
	oauth    oauth2.Config
}

// NewOIDC performs discovery for each configured provider.
func NewOIDC(ctx context.Context, cfg *config.Config, st *store.Store, tokens *Tokens) (*OIDC, error) {
	o := &OIDC{providers: map[string]*oidcProvider{}, store: st, tokens: tokens, scimTeams: cfg.SCIM.Enabled}
	for _, e := range cfg.Auth.BootstrapAdminEmails {
		o.bootstrap = append(o.bootstrap, strings.ToLower(e))
	}
	redirect := strings.TrimRight(cfg.Server.PublicURL, "/") + "/auth/oidc/callback"
	for _, pc := range cfg.Auth.OIDC {
		secret := config.Secret(pc.ClientSecretEnv)
		if pc.ClientSecretEnv != "" && secret == "" {
			return nil, fmt.Errorf("oidc %s: the variable named by client_secret_env is empty", pc.Name)
		}
		p, err := oidc.NewProvider(ctx, pc.Issuer)
		if err != nil {
			return nil, fmt.Errorf("oidc %s: discovery: %w", pc.Name, err)
		}
		scopes := pc.Scopes
		if len(scopes) == 0 {
			scopes = []string{oidc.ScopeOpenID, "email", "profile"}
		}
		o.providers[pc.Name] = &oidcProvider{
			cfg:      pc,
			verifier: p.Verifier(&oidc.Config{ClientID: pc.ClientID}),
			oauth: oauth2.Config{ClientID: pc.ClientID, ClientSecret: secret, Endpoint: p.Endpoint(),
				RedirectURL: redirect, Scopes: scopes},
		}
	}
	return o, nil
}

// Providers lists configured provider names.
func (o *OIDC) Providers() []string {
	var out []string
	for k := range o.providers {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// WebLogin is the cliPort value for a browser (web UI) login.
const WebLogin = -1

// LoginURL starts a login. cliPort>0 means a CLI is waiting on loopback;
// WebLogin means the web UI; 0 shows a code page. fresh asks the provider
// to sign the person in again (prompt=login, max_age=0), for a re-check.
func (o *OIDC) LoginURL(ctx context.Context, provider string, cliPort int, fresh bool) (string, error) {
	p, ok := o.providers[provider]
	if !ok {
		return "", errors.New("unknown identity provider")
	}
	if cliPort < WebLogin || cliPort > 65535 {
		return "", errors.New("invalid cli port")
	}
	state, nonce, verifier := randomToken(""), randomToken(""), oauth2.GenerateVerifier()
	if err := o.store.PutOIDCState(ctx, &store.OIDCState{
		State: state, Provider: provider, Nonce: nonce, Verifier: verifier, CLIPort: cliPort,
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}); err != nil {
		return "", err
	}
	opts := []oauth2.AuthCodeOption{oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)}
	if v := p.cfg.MFAACRValues; v != "" {
		opts = append(opts, oauth2.SetAuthURLParam("acr_values", v))
	}
	if fresh {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	}
	return p.oauth.AuthCodeURL(state, opts...), nil
}

type claims struct {
	Email         string   `json:"email"`
	EmailVerified *bool    `json:"email_verified"`
	Name          string   `json:"name"`
	PreferredUser string   `json:"preferred_username"`
	Nonce         string   `json:"nonce"`
	Groups        []string `json:"-"`
	AMR           []string `json:"amr"`
	ACR           string   `json:"acr"`
	AuthTime      float64  `json:"auth_time"`
}

// CallbackResult is the outcome of a completed login.
type CallbackResult struct {
	User     *store.User
	Provider string
	CLIPort  int
	// MFAMode is the provider's mfa setting; TokenMFA reports that the ID
	// token says MFA happened (amr/acr), at AuthTime (the sign-in time
	// the provider reports, else now).
	MFAMode  string
	TokenMFA bool
	AuthTime time.Time
	// Teams the sign-in added the user to or removed them from, through
	// teams linked to SSO groups.
	TeamsAdded, TeamsRemoved []store.TeamChange
}

// Callback completes the authorization-code flow and provisions the user.
func (o *OIDC) Callback(ctx context.Context, state, code string) (*CallbackResult, error) {
	st, err := o.store.TakeOIDCState(ctx, state)
	if err != nil {
		return nil, errors.New("invalid or expired login state")
	}
	p := o.providers[st.Provider]
	if p == nil {
		return nil, errors.New("unknown identity provider")
	}
	tok, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(st.Verifier))
	if err != nil {
		return nil, fmt.Errorf("code exchange failed: %w", err)
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok {
		return nil, errors.New("no id_token in token response")
	}
	idt, err := p.verifier.Verify(ctx, raw) // checks signature, iss, aud, exp
	if err != nil {
		return nil, fmt.Errorf("id_token verification failed: %w", err)
	}
	var c claims
	if err := idt.Claims(&c); err != nil {
		return nil, err
	}
	if c.Nonce != st.Nonce {
		return nil, errors.New("nonce mismatch")
	}
	var all map[string]any
	_ = idt.Claims(&all)
	var groupsUnknown bool
	c.Groups, groupsUnknown = groupsFromClaims(all, p.cfg.GroupsClaim)

	email := strings.ToLower(strings.TrimSpace(c.Email))
	if email == "" && strings.Contains(c.PreferredUser, "@") {
		// Entra ID often omits email; preferred_username is the UPN.
		email = strings.ToLower(c.PreferredUser)
	}
	if email == "" {
		return nil, errors.New("identity provider did not return an email")
	}
	if c.EmailVerified != nil && !*c.EmailVerified {
		return nil, errors.New("email address is not verified")
	}
	if len(p.cfg.AllowedDomains) > 0 {
		domain := email[strings.LastIndex(email, "@")+1:]
		if !slices.Contains(p.cfg.AllowedDomains, domain) {
			return nil, errors.New("email domain is not allowed")
		}
	}

	role := o.mapRole(p.cfg, c.Groups)
	isBootstrap := slices.Contains(o.bootstrap, email)
	if isBootstrap {
		role = RoleAdmin
	}

	u, err := o.store.GetUserByEmail(ctx, email)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if role == "" {
			return nil, errors.New("no role mapped for this account; contact an administrator")
		}
		u = &store.User{Email: email, Name: firstNonEmpty(c.Name, email), Role: role,
			OIDCIssuer: idt.Issuer, OIDCSubject: idt.Subject, LastLoginAt: time.Now()}
		if err := o.store.CreateUser(ctx, u); err != nil {
			return nil, err
		}
		slog.Info("provisioned user via sso", "user_id", u.ID, "role", role, "idp", st.Provider)
	case err != nil:
		return nil, err
	default:
		if u.Disabled {
			return nil, errors.New("account is disabled")
		}
		// Bind identity to (issuer, subject) on first login; afterwards refuse a
		// different IdP identity claiming the same email (account takeover).
		if u.OIDCSubject != "" && (u.OIDCIssuer != idt.Issuer || u.OIDCSubject != idt.Subject) {
			return nil, errors.New("this email is bound to a different identity")
		}
		u.OIDCIssuer, u.OIDCSubject = idt.Issuer, idt.Subject
		// Sync role from IdP groups when a mapping is configured.
		if len(p.cfg.RoleMapping) > 0 || isBootstrap {
			if role == "" {
				return nil, errors.New("no role mapped for this account")
			}
			if role != u.Role {
				slog.Info("role synced from idp", "user_id", u.ID, "from", u.Role, "to", role)
				u.Role = role
			}
		}
		u.LastLoginAt = time.Now()
		if c.Name != "" {
			u.Name = c.Name
		}
		if err := o.store.UpdateUser(ctx, u); err != nil {
			return nil, err
		}
	}

	res := &CallbackResult{User: u, Provider: st.Provider, CLIPort: st.CLIPort, MFAMode: p.cfg.MFAMode(),
		TokenMFA: tokenMFA(p.cfg, c), AuthTime: time.Now().UTC()}
	if at := int64(c.AuthTime); at > 0 && at <= time.Now().Unix()+60 {
		res.AuthTime = time.Unix(at, 0).UTC()
	}
	switch {
	case o.scimTeams:
		// With SCIM on, SCIM keeps teams linked to groups current.
	case groupsUnknown:
		slog.Warn("sso groups claim overflowed; team memberships not synced", "user_id", u.ID, "idp", st.Provider)
	default:
		// Teams linked to SSO groups follow the groups in this sign-in.
		if res.TeamsAdded, res.TeamsRemoved, err = o.store.SyncGroupTeams(ctx, u.ID, c.Groups, store.TeamSourceSSO); err != nil {
			return nil, fmt.Errorf("sync teams: %w", err)
		}
	}

	return res, nil
}

// tokenMFA reports whether an ID token says the sign-in used MFA: an amr
// value or the acr value the provider's settings count as MFA.
func tokenMFA(pc config.OIDCProvider, c claims) bool {
	for _, a := range c.AMR {
		if slices.Contains(pc.MFAClaims(), a) {
			return true
		}
	}
	return c.ACR != "" && slices.Contains(pc.MFAACR, c.ACR)
}

// mapRole picks the most privileged role among the user's mapped groups.
func (o *OIDC) mapRole(pc config.OIDCProvider, groups []string) string {
	rank := map[string]int{RoleViewer: 1, RoleOperator: 2, RoleAdmin: 3}
	best := pc.DefaultRole
	for _, g := range groups {
		if r, ok := pc.RoleMapping[g]; ok && rank[r] > rank[best] {
			best = r
		}
	}
	return best
}

// ExchangeCode trades a one-time login code for a session token.
func (o *OIDC) ExchangeCode(ctx context.Context, code string) (string, time.Time, error) {
	return o.tokens.ExchangeCode(ctx, code)
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// groupsFromClaims reads the groups claim (default "groups") from an ID
// token's claims. unknown is true when the identity provider left the
// claim out because the user is in too many groups (Entra ID names it in
// _claim_names instead): the groups are then unknown, not none.
func groupsFromClaims(all map[string]any, claim string) (groups []string, unknown bool) {
	if claim == "" {
		claim = "groups"
	}
	if gs, ok := all[claim].([]any); ok {
		for _, g := range gs {
			if s, ok := g.(string); ok {
				groups = append(groups, s)
			}
		}
		return groups, false
	}
	if names, ok := all["_claim_names"].(map[string]any); ok {
		_, unknown = names[claim]
	}
	return nil, unknown
}
