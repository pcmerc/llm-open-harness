package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	jose "github.com/go-jose/go-jose/v4"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// fakeIdP is a minimal OIDC provider: discovery, keys and a token
// endpoint that returns an ID token with the claims a test sets.
type fakeIdP struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	claims map[string]any // extra claims of the next ID token
	nonce  string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{key: key}
	mux := http.NewServeMux()
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": f.srv.URL, "authorization_endpoint": f.srv.URL + "/auth",
			"token_endpoint": f.srv.URL + "/token", "jwks_uri": f.srv.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		c := map[string]any{"iss": f.srv.URL, "aud": "client", "sub": "subject-1", "email": "mfa@example.com",
			"email_verified": true, "nonce": f.nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range f.claims {
			c[k] = v
		}
		payload, _ := json.Marshal(c)
		sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
		if err != nil {
			t.Error(err)
			return
		}
		jws, err := sig.Sign(payload)
		if err != nil {
			t.Error(err)
			return
		}
		raw, _ := jws.CompactSerialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": raw, "expires_in": 3600})
	})
	return f
}

func TestOIDCTokenMFA(t *testing.T) {
	idp := newFakeIdP(t)
	ctx := oidc.ClientContext(context.Background(), idp.srv.Client())
	st, err := store.Open(ctx, "sqlite", "file:"+filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tokens, _ := NewTokens(st, time.Hour, []byte(strings.Repeat("p", 32)))
	cfg := &config.Config{}
	cfg.Server.PublicURL = "https://harness.example.com"
	cfg.Auth.OIDC = []config.OIDCProvider{{Name: "idp", Issuer: idp.srv.URL, ClientID: "client", DefaultRole: RoleViewer,
		MFAACR: []string{"urn:example:mfa"}, MFAACRValues: "urn:example:mfa"}}
	o, err := NewOIDC(ctx, cfg, st, tokens)
	if err != nil {
		t.Fatal(err)
	}

	login := func(fresh bool, claims map[string]any) (*CallbackResult, url.Values) {
		t.Helper()
		u, err := o.LoginURL(ctx, "idp", WebLogin, fresh)
		if err != nil {
			t.Fatal(err)
		}
		pu, _ := url.Parse(u)
		q := pu.Query()
		idp.nonce, idp.claims = q.Get("nonce"), claims
		res, err := o.Callback(ctx, q.Get("state"), "code")
		if err != nil {
			t.Fatal(err)
		}
		return res, q
	}

	res, q := login(false, nil)
	if res.TokenMFA || res.MFAMode != config.MFAAuto || res.Provider != "idp" || q.Get("acr_values") != "urn:example:mfa" ||
		q.Get("prompt") != "" || q.Get("max_age") != "" {
		t.Fatalf("no amr: %+v %v", res, q)
	}
	if time.Since(res.AuthTime) > time.Minute {
		t.Fatalf("auth time without auth_time: %v", res.AuthTime)
	}
	authAt := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	res, q = login(true, map[string]any{"amr": []string{"pwd", "mfa"}, "auth_time": authAt.Unix()})
	if !res.TokenMFA || !res.AuthTime.Equal(authAt) || q.Get("prompt") != "login" || q.Get("max_age") != "0" {
		t.Fatalf("amr mfa: %+v %v", res, q)
	}
	if res, _ = login(false, map[string]any{"amr": []string{"pwd", "otp"}}); res.TokenMFA {
		t.Fatal("otp alone counted, but mfa_amr defaults to [mfa]")
	}
	if res, _ = login(false, map[string]any{"acr": "urn:example:mfa"}); !res.TokenMFA {
		t.Fatal("configured acr not counted")
	}
	// A future auth_time is not believed.
	if res, _ = login(false, map[string]any{"amr": []string{"mfa"}, "auth_time": time.Now().Add(time.Hour).Unix()}); time.Until(res.AuthTime) > time.Minute {
		t.Fatalf("future auth_time used: %v", res.AuthTime)
	}
}
