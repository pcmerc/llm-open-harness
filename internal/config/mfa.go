package config

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// MFA is multi-factor authentication for sign-ins.
//
// Mode says who needs a second factor: nobody (off: the feature is gone,
// and factors people set up earlier are ignored), the people who turned it
// on for their account (optional, the default), or everyone (required). A
// second factor is an MFA the identity provider reports in the ID token
// (amr/acr claims) or one of the harness's own factors (passkeys,
// authenticator apps), as each provider's mfa setting says. Sign-ins with
// an API key in the browser always use the harness's factors. Sensitive
// actions (administration, new API keys, changes to factors) also need an
// MFA check within recent, from everyone (required) or from the sessions
// that passed one (optional).
type MFA struct {
	// Mode is off, optional (default) or required.
	Mode string `yaml:"mode"`
	// Recent is how long an MFA check covers sensitive actions (default
	// 15m, 1m to 24h).
	Recent time.Duration `yaml:"recent"`
	// Passkeys allows passkeys and security keys (WebAuthn; default on).
	// They need server.public_url, which names the site they belong to.
	Passkeys *bool `yaml:"passkeys"`
	// TOTP allows authenticator apps (6-digit codes; default on).
	TOTP *bool `yaml:"totp"`
	// Issuer names the harness in authenticator apps and passkey prompts
	// (default "LLM Open Harness").
	Issuer string `yaml:"issuer"`
	// MaxFactors bounds the factors one person has (default 10).
	MaxFactors int `yaml:"max_factors"`
}

// MFA modes.
const (
	MFAOff      = "off"      // no second factors at all
	MFAOptional = "optional" // each person chooses
	MFARequired = "required" // everyone
)

// IsRequired reports whether every sign-in needs a second factor.
func (m MFA) IsRequired() bool { return m.Mode == MFARequired }

// IsOff reports whether two-step sign-in is turned off.
func (m MFA) IsOff() bool { return m.Mode == MFAOff }

// PasskeysOn reports whether passkeys may be used.
func (m MFA) PasskeysOn() bool { return m.Passkeys == nil || *m.Passkeys }

// TOTPOn reports whether authenticator apps may be used.
func (m MFA) TOTPOn() bool { return m.TOTP == nil || *m.TOTP }

// APIKeys controls API keys: bearer credentials for the CLI and
// automation, which can't carry a second factor themselves. Keys are only
// made from a sign-in that passed MFA.
type APIKeys struct {
	// Disabled turns API keys off: existing keys stop working.
	Disabled bool `yaml:"disabled"`
	// Roles may use API keys; empty = every role. Keys of people in other
	// roles stop working.
	Roles []string `yaml:"roles"`
	// MaxDays caps a key's lifetime, also for keys made before the cap
	// was lowered (default 90, at most 3650).
	MaxDays int `yaml:"max_days"`
	// AdminActions lets API keys do the administration that otherwise
	// needs a recent MFA check (default off: administrators sign in).
	AdminActions bool `yaml:"admin_actions"`
}

// RoleAllowed reports whether people in role may use API keys.
func (k APIKeys) RoleAllowed(role string) bool {
	if k.Disabled {
		return false
	}
	if len(k.Roles) == 0 {
		return true
	}
	for _, r := range k.Roles {
		if r == role {
			return true
		}
	}
	return false
}

// MaxAge is the longest an API key may live.
func (k APIKeys) MaxAge() time.Duration { return time.Duration(k.MaxDays) * 24 * time.Hour }

// OIDC provider MFA modes.
const (
	MFAAuto    = "auto"    // the ID token's MFA, else the harness's factor
	MFAToken   = "token"   // only the ID token's MFA
	MFAHarness = "harness" // always the harness's factor
)

// MFAMode is the provider's mfa setting with its default.
func (o OIDCProvider) MFAMode() string {
	if o.MFA == "" {
		return MFAAuto
	}
	return o.MFA
}

// MFAClaims are the amr values that count as MFA (default [mfa]).
func (o OIDCProvider) MFAClaims() []string {
	if len(o.MFAAMR) == 0 {
		return []string{"mfa"}
	}
	return o.MFAAMR
}

func (c *Config) defaultMFA() {
	m := &c.Auth.MFA
	if m.Mode == "" {
		m.Mode = MFAOptional
	}
	if m.Recent == 0 {
		m.Recent = 15 * time.Minute
	}
	if m.Issuer == "" {
		m.Issuer = "LLM Open Harness"
	}
	if m.MaxFactors == 0 {
		m.MaxFactors = 10
	}
	if c.Auth.APIKeys.MaxDays == 0 {
		c.Auth.APIKeys.MaxDays = 90
	}
}

func (c *Config) validateMFA() error {
	m := c.Auth.MFA
	bad := func(f string, a ...any) error { return fmt.Errorf("config: auth.mfa: "+f, a...) }
	switch m.Mode {
	case MFAOff, MFAOptional, MFARequired:
	default:
		return bad("mode must be off, optional or required")
	}
	if m.Recent < time.Minute || m.Recent > 24*time.Hour {
		return bad("recent must be between 1m and 24h")
	}
	if len(m.Issuer) > 64 || strings.ContainsAny(m.Issuer, ":\r\n") {
		return bad("issuer must be at most 64 characters without a colon")
	}
	if m.MaxFactors < 1 || m.MaxFactors > 50 {
		return bad("max_factors must be 1..50")
	}
	ownFactors := m.TOTPOn() || (m.PasskeysOn() && c.Server.PublicURL != "")
	needOwn := len(c.Auth.OIDC) == 0 // API key sign-in in the browser
	for _, o := range c.Auth.OIDC {
		switch o.MFAMode() {
		case MFAAuto, MFAHarness:
			needOwn = true
		case MFAToken:
		default:
			return fmt.Errorf("config: oidc %q: mfa must be auto, token or harness", o.Name)
		}
		for _, v := range append(append([]string{}, o.MFAAMR...), o.MFAACR...) {
			if v == "" || len(v) > 200 {
				return fmt.Errorf("config: oidc %q: mfa_amr and mfa_acr values must be 1..200 characters", o.Name)
			}
		}
		if len(o.MFAACRValues) > 500 {
			return fmt.Errorf("config: oidc %q: mfa_acr_values is too long", o.Name)
		}
	}
	if !m.IsOff() && needOwn && !ownFactors {
		return bad("sign-ins need the harness's own factors, but totp is off and passkeys are off or lack server.public_url (set mode: off, or each oidc provider's mfa: token)")
	}
	k := c.Auth.APIKeys
	if k.MaxDays < 1 || k.MaxDays > 3650 {
		return errors.New("config: auth.api_keys.max_days must be 1..3650")
	}
	for _, r := range k.Roles {
		if !validRoles[r] {
			return fmt.Errorf("config: auth.api_keys.roles: %q is not a role", r)
		}
	}
	if len(c.Auth.OIDC) == 0 && !k.RoleAllowed("admin") {
		return errors.New("config: auth.api_keys: without SSO, administrators sign in with an API key; keep keys on for admin")
	}
	return nil
}
