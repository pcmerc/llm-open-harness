package store

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

func TestFloat16(t *testing.T) {
	for _, f := range []float32{0, 1, -1, 0.5, 0.1234, -0.0421, 65504, 1e-5, 3e-8} {
		got := float32From16(float16(f))
		if d := math.Abs(float64(got - f)); d > math.Abs(float64(f))/1000+6e-8 {
			t.Errorf("%g -> %g", f, got)
		}
	}
	if !math.IsInf(float64(float32From16(float16(1e9))), 1) || !math.IsNaN(float64(float32From16(float16(float32(math.NaN()))))) {
		t.Error("inf/nan")
	}
}

func TestEmbeddings(t *testing.T) {
	for driver, dsn := range dialects(t) {
		for _, sealed := range []bool{false, true} {
			name := driver + "/plain"
			if sealed {
				name = driver + "/sealed"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				s, err := Open(ctx, driver, dsn)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if sealed {
					s.Keys = keyring(t, 1)
				}
				u := &User{Email: NewID() + "@example.com", Role: "operator"}
				v := &User{Email: NewID() + "@example.com", Role: "viewer"}
				for _, x := range []*User{u, v} {
					if err := s.CreateUser(ctx, x); err != nil {
						t.Fatal(err)
					}
				}
				c := &Chat{UserID: u.ID, Title: "budget planning"}
				cv := &Chat{UserID: v.ID, Title: "viewer chat"}
				for _, x := range []*Chat{c, cv} {
					if err := s.CreateChat(ctx, x); err != nil {
						t.Fatal(err)
					}
				}
				model := EmbedModelID("openai|m|0|" + NewID())
				mine := func(cs []EmbedCandidate) []EmbedCandidate {
					var out []EmbedCandidate
					for _, x := range cs {
						if x.UserID == u.ID || x.UserID == v.ID {
							out = append(out, x)
						}
					}
					return out
				}
				cands, err := s.EmbedCandidates(ctx, EmbedChat, model, []string{"operator"}, 1000)
				cands = mine(cands)
				if err != nil || len(cands) != 1 || cands[0].ItemID != c.ID || cands[0].Role != "operator" {
					t.Fatalf("candidates: %+v %v", cands, err)
				}
				e := &Embedding{UserID: u.ID, Kind: EmbedChat, ItemID: c.ID, Model: model, Chunks: 2, Dims: 3,
					Hash: EmbedHash("budget planning"), Vectors: []float32{1, 0, 0, 0, 0.6, 0.8}}
				if err := s.PutEmbedding(ctx, e); err != nil {
					t.Fatal(err)
				}
				var raw string
				if err := s.queryRow(ctx, `SELECT data FROM embeddings WHERE item_id=?`, c.ID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if sealed == strings.HasPrefix(raw, "p:") {
					t.Fatalf("sealed=%v but stored %q…", sealed, raw[:8])
				}
				got, err := s.GetEmbedding(ctx, EmbedChat, c.ID)
				if err != nil || got.Chunks != 2 || got.Hash != e.Hash || math.Abs(float64(got.Vector(1)[2]-0.8)) > 1e-3 {
					t.Fatalf("get: %+v %v", got, err)
				}
				// Indexed and unchanged: no longer a candidate; a newer
				// change or another model makes it one again.
				if cands, _ = s.EmbedCandidates(ctx, EmbedChat, model, nil, 1000); len(mine(cands)) != 1 || mine(cands)[0].ItemID != cv.ID {
					t.Fatalf("after put: %+v", cands)
				}
				if cands, _ = s.EmbedCandidates(ctx, EmbedChat, "other", []string{"operator"}, 1000); len(mine(cands)) != 1 {
					t.Fatalf("other model: %+v", cands)
				}
				time.Sleep(5 * time.Millisecond)
				c.Title = "budget 2027"
				if err := s.UpdateChat(ctx, c); err != nil {
					t.Fatal(err)
				}
				if cands, _ = s.EmbedCandidates(ctx, EmbedChat, model, []string{"operator"}, 1000); len(mine(cands)) != 1 {
					t.Fatalf("after change: %+v", cands)
				}
				list, err := s.ListEmbeddings(ctx, u.ID, model, EmbedSearchKinds)
				if err != nil || len(list) != 1 {
					t.Fatalf("list: %v %v", list, err)
				}
				if list, _ = s.ListEmbeddings(ctx, v.ID, model, EmbedSearchKinds); len(list) != 0 {
					t.Fatal("another user's vectors listed")
				}
				// Role pruning and deleted items.
				ev := &Embedding{UserID: v.ID, Kind: EmbedChat, ItemID: cv.ID, Model: model, Chunks: 1, Dims: 1, Vectors: []float32{1}}
				if err := s.PutEmbedding(ctx, ev); err != nil {
					t.Fatal(err)
				}
				if n, err := s.PruneEmbeddings(ctx, model, []string{"operator"}); err != nil || n != 1 {
					t.Fatalf("prune roles: %d %v", n, err)
				}
				// Deleting an item deletes its vectors at once.
				if err := s.DeleteChat(ctx, c.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := s.GetEmbedding(ctx, EmbedChat, c.ID); err != ErrNotFound {
					t.Fatalf("still there: %v", err)
				}
				// Rows whose item is gone some other way are pruned.
				orphan := &Embedding{UserID: u.ID, Kind: EmbedSession, ItemID: NewID(), Model: model, Chunks: 1, Dims: 1, Vectors: []float32{1}}
				if err := s.PutEmbedding(ctx, orphan); err != nil {
					t.Fatal(err)
				}
				if n, err := s.PruneEmbeddings(ctx, model, nil); err != nil || n != 1 {
					t.Fatalf("prune deleted: %d %v", n, err)
				}
				// Lease.
				job := "embed-" + NewID()
				if ok, err := s.AcquireNamedLease(ctx, job, "a", time.Minute); !ok || err != nil {
					t.Fatalf("lease a: %v %v", ok, err)
				}
				if ok, _ := s.AcquireNamedLease(ctx, job, "b", time.Minute); ok {
					t.Fatal("b took a's lease")
				}
				if ok, _ := s.AcquireNamedLease(ctx, job, "a", time.Minute); !ok {
					t.Fatal("a couldn't renew")
				}
			})
		}
	}
}
