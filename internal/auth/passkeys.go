package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Passkeys runs WebAuthn ceremonies for passkeys and security keys. The
// relying party is server.public_url: passkeys work only on that origin,
// so a look-alike site can't use them.
type Passkeys struct {
	w *webauthn.WebAuthn
}

// passkeyTimeout bounds a ceremony (the browser's prompt).
const passkeyTimeout = 5 * time.Minute

// NewPasskeys sets up WebAuthn for the site at publicURL.
func NewPasskeys(name, publicURL string) (*Passkeys, error) {
	u, err := url.Parse(publicURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Hostname() != "localhost") {
		return nil, errors.New("passkeys need server.public_url with https (or http://localhost)")
	}
	t := webauthn.TimeoutConfig{Enforce: true, Timeout: passkeyTimeout, TimeoutUVD: passkeyTimeout}
	w, err := webauthn.New(&webauthn.Config{
		RPID: u.Hostname(), RPDisplayName: name, RPOrigins: []string{u.Scheme + "://" + u.Host},
		AttestationPreference: protocol.PreferNoAttestation,
		Timeouts:              webauthn.TimeoutsConfig{Login: t, Registration: t},
	})
	if err != nil {
		return nil, err
	}
	return &Passkeys{w: w}, nil
}

type passkeyUser struct {
	u     *store.User
	creds []webauthn.Credential
}

// The user handle is the account id: random, and no personal data.
func (p passkeyUser) WebAuthnID() []byte                         { return []byte(p.u.ID) }
func (p passkeyUser) WebAuthnName() string                       { return p.u.Email }
func (p passkeyUser) WebAuthnDisplayName() string                { return firstNonEmpty(p.u.Name, p.u.Email) }
func (p passkeyUser) WebAuthnCredentials() []webauthn.Credential { return p.creds }

// Passkey is a stored passkey: its factor id and credential.
type Passkey struct {
	FactorID string
	Cred     webauthn.Credential
}

// LoadPasskeys reads the credentials of a user's passkey factors.
func LoadPasskeys(fs []*store.MFAFactor) ([]Passkey, error) {
	var out []Passkey
	for _, f := range fs {
		if f.Kind != store.FactorPasskey {
			continue
		}
		var c webauthn.Credential
		if err := json.Unmarshal([]byte(f.Secret), &c); err != nil {
			return nil, fmt.Errorf("passkey %s: %w", f.ID, err)
		}
		out = append(out, Passkey{FactorID: f.ID, Cred: c})
	}
	return out, nil
}

func creds(ps []Passkey) []webauthn.Credential {
	out := make([]webauthn.Credential, len(ps))
	for i, p := range ps {
		out[i] = p.Cred
	}
	return out
}

// BeginRegister starts adding a passkey. It returns the options for the
// browser (navigator.credentials.create) and the state to keep.
func (k *Passkeys) BeginRegister(u *store.User, have []Passkey) (options any, state string, err error) {
	pu := passkeyUser{u: u, creds: creds(have)}
	var excl []protocol.CredentialDescriptor
	for _, c := range pu.creds {
		excl = append(excl, c.Descriptor())
	}
	cc, sd, err := k.w.BeginRegistration(pu, webauthn.WithExclusions(excl),
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementPreferred))
	if err != nil {
		return nil, "", err
	}
	b, err := json.Marshal(sd)
	return cc, string(b), err
}

// FinishRegister checks the browser's answer and returns the credential
// (JSON) to store.
func (k *Passkeys) FinishRegister(u *store.User, have []Passkey, state string, answer []byte) (string, error) {
	var sd webauthn.SessionData
	if err := json.Unmarshal([]byte(state), &sd); err != nil {
		return "", err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(answer)
	if err != nil {
		return "", err
	}
	c, err := k.w.CreateCredential(passkeyUser{u: u, creds: creds(have)}, sd, parsed)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(c)
	return string(b), err
}

// BeginLogin starts a passkey check for a user with passkeys.
func (k *Passkeys) BeginLogin(u *store.User, have []Passkey) (options any, state string, err error) {
	if len(have) == 0 {
		return nil, "", errors.New("no passkeys")
	}
	ca, sd, err := k.w.BeginLogin(passkeyUser{u: u, creds: creds(have)})
	if err != nil {
		return nil, "", err
	}
	b, err := json.Marshal(sd)
	return ca, string(b), err
}

// FinishLogin checks the browser's answer. It returns the factor that was
// used and its updated credential (JSON) to store.
func (k *Passkeys) FinishLogin(u *store.User, have []Passkey, state string, answer []byte) (factorID, cred string, err error) {
	var sd webauthn.SessionData
	if err := json.Unmarshal([]byte(state), &sd); err != nil {
		return "", "", err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(answer)
	if err != nil {
		return "", "", err
	}
	c, err := k.w.ValidateLogin(passkeyUser{u: u, creds: creds(have)}, sd, parsed)
	if err != nil {
		return "", "", err
	}
	if c.Authenticator.CloneWarning {
		// The signature counter went backwards: the key may be copied.
		return "", "", errors.New("passkey signature counter went backwards")
	}
	for _, p := range have {
		if bytes.Equal(p.Cred.ID, c.ID) {
			b, err := json.Marshal(c)
			return p.FactorID, string(b), err
		}
	}
	return "", "", errors.New("unknown passkey")
}
