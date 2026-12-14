package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestGitStore(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.Keys = keyring(t, 1)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			u := &User{Email: NewID() + "@example.com", Role: "operator"}
			must(s.CreateUser(ctx, u))

			// Accounts: sealed tokens, one per host, replaced on reconnect.
			exp := time.Now().Add(time.Hour).Truncate(time.Millisecond)
			a := &GitAccount{UserID: u.ID, Host: "github", Kind: GitOAuth, Login: "ada", Token: "gho_secret", RefreshToken: "ghr_secret", ExpiresAt: exp}
			must(s.PutGitAccount(ctx, a))
			var raw string
			must(s.queryRow(ctx, `SELECT token FROM git_accounts WHERE id=?`, a.ID).Scan(&raw))
			if strings.Contains(raw, "gho_secret") {
				t.Fatal("token stored in plain text")
			}
			got, err := s.GetGitAccount(ctx, u.ID, "github")
			must(err)
			if got.Token != "gho_secret" || got.RefreshToken != "ghr_secret" || !got.ExpiresAt.Equal(exp) || got.Login != "ada" {
				t.Fatalf("account: %+v", got)
			}
			must(s.PutGitAccount(ctx, &GitAccount{UserID: u.ID, Host: "github", Kind: GitToken, Login: "ada", Token: "ghp_new"}))
			must(s.PutGitAccount(ctx, &GitAccount{UserID: u.ID, Host: "gitlab", Kind: GitToken, Login: "ada", Token: "glpat"}))
			list, err := s.ListGitAccounts(ctx, u.ID)
			must(err)
			if len(list) != 2 || list[0].Token != "ghp_new" || !list[0].ExpiresAt.IsZero() {
				t.Fatalf("list: %+v", list)
			}

			// Refresh writes only if nobody refreshed first.
			cur, _ := s.GetGitAccount(ctx, u.ID, "gitlab")
			stale := *cur
			time.Sleep(2 * time.Millisecond)
			if ok, err := s.UpdateGitTokens(ctx, cur, "t2", "r2", exp); err != nil || !ok {
				t.Fatalf("refresh: %v %v", ok, err)
			}
			if ok, _ := s.UpdateGitTokens(ctx, &stale, "t3", "r3", exp); ok {
				t.Fatal("stale refresh overwrote a newer token")
			}
			if g, _ := s.GetGitAccount(ctx, u.ID, "gitlab"); g.Token != "t2" || g.RefreshToken != "r2" {
				t.Fatalf("after refresh: %+v", g)
			}

			// OAuth states work once and expire.
			must(s.PutGitOAuthState(ctx, "h1"+NewID(), u.ID, "github", "v", time.Minute))
			st := "h2" + NewID()
			must(s.PutGitOAuthState(ctx, st, u.ID, "github", "verifier", time.Minute))
			if uid, host, v, err := s.TakeGitOAuthState(ctx, st); err != nil || uid != u.ID || host != "github" || v != "verifier" {
				t.Fatalf("take: %s %s %s %v", uid, host, v, err)
			}
			if _, _, _, err := s.TakeGitOAuthState(ctx, st); !errors.Is(err, ErrNotFound) {
				t.Fatalf("reused state: %v", err)
			}
			old := "h3" + NewID()
			must(s.PutGitOAuthState(ctx, old, u.ID, "github", "v", -time.Second))
			if _, _, _, err := s.TakeGitOAuthState(ctx, old); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expired state: %v", err)
			}

			// Session repositories.
			sess := &Session{UserID: u.ID, Model: "m", Status: "idle"}
			must(s.CreateSession(ctx, sess))
			r := &SessionRepo{SessionID: sess.ID, Host: "github", Repo: "acme/app", BaseBranch: "main"}
			must(s.PutSessionRepo(ctx, r))
			if err := s.PutSessionRepo(ctx, r); !errors.Is(err, ErrConflict) {
				t.Fatalf("second repo: %v", err)
			}
			r.State, r.Head, r.Branch, r.PRURL = RepoReady, "abc", "harness/x", "https://example/pr/1"
			must(s.UpdateSessionRepo(ctx, r))
			gr, err := s.GetSessionRepo(ctx, sess.ID)
			must(err)
			if gr.State != RepoReady || gr.Branch != "harness/x" || gr.PRURL == "" || gr.Repo != "acme/app" {
				t.Fatalf("repo: %+v", gr)
			}
			must(s.DeleteSession(ctx, sess.ID))
			if _, err := s.GetSessionRepo(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("repo after session delete: %v", err)
			}

			// Purging the user removes their accounts.
			_, err = s.DeleteUser(ctx, u.ID, "")
			must(err)
			if list, _ := s.ListGitAccounts(ctx, u.ID); len(list) != 0 {
				t.Fatalf("accounts after purge: %+v", list)
			}
		})
	}
}
