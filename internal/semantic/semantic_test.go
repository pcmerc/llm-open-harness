package semantic

import (
	"context"
	"hash/fnv"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// fakeEmbedder puts each word in one of 32 dimensions; synonyms share one,
// so texts match by meaning without sharing words.
type fakeEmbedder struct {
	mu    sync.Mutex
	texts []string
	kinds []llm.EmbedKind
}

var synonyms = map[string]string{"automobile": "car", "vehicle": "car", "salary": "pay", "wages": "pay", "compensation": "pay"}

func (f *fakeEmbedder) Embed(_ context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	f.mu.Lock()
	f.texts = append(f.texts, req.Texts...)
	f.kinds = append(f.kinds, req.Kind)
	f.mu.Unlock()
	out := &llm.EmbedResponse{InputTokens: len(req.Texts)}
	for _, t := range req.Texts {
		v := make([]float32, 32)
		for _, w := range docs.Tokenize(t) {
			if s, ok := synonyms[w]; ok {
				w = s
			}
			h := fnv.New32a()
			h.Write([]byte(w))
			v[h.Sum32()%32]++
		}
		out.Vectors = append(out.Vectors, v)
	}
	return out, nil
}

func (f *fakeEmbedder) sent() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.texts, "\n")
}

func setup(t *testing.T, ec config.Embeddings, local bool) (*Service, *store.Store, *fakeEmbedder) {
	t.Helper()
	st, err := store.Open(context.Background(), "sqlite", "file:"+filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fe := &fakeEmbedder{}
	if ec.BatchSize == 0 {
		ec.BatchSize = 2
	}
	ec.MaxChunks, ec.Timeout, ec.IndexInterval, ec.Model = 400, time.Second, time.Minute, "fake"
	svc := &Service{Store: st, Emb: &registry.Embedding{Embeddings: ec, Embedder: fe, Local: local, Key: "fake"},
		ModelLocal: func(alias string) bool { return alias != "cloud-model" }}
	return svc, st, fe
}

func user(t *testing.T, st *store.Store, role string) *store.User {
	u := &store.User{Email: store.NewID() + "@example.com", Role: role}
	if err := st.CreateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestSearchByMeaningAndRules(t *testing.T) {
	ctx := context.Background()
	svc, st, fe := setup(t, config.Embeddings{AllowedRoles: []string{"operator"}, QueryPrefix: "q: ", DocumentPrefix: "d: "}, false)
	u := user(t, st, "operator")
	viewer := user(t, st, "viewer")
	mk := func(owner *store.User, title, model, text string) *store.Chat {
		c := &store.Chat{UserID: owner.ID, Title: title, Model: model}
		if err := st.CreateChat(ctx, c); err != nil {
			t.Fatal(err)
		}
		if err := st.AddChatMessage(ctx, owner.ID, &store.ChatMessage{ChatID: c.ID, Role: store.ChatUser, Content: `{"text":"` + text + `"}`, Status: "done"}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	cars := mk(u, "Buying advice", "cloud-model", "which automobile should I get")
	pay := mk(u, "Negotiation", "cloud-model", "how to ask for higher wages")
	secret := mk(u, "Private notes", "local-model", "automobile insurance secrets")
	mk(viewer, "Viewer chat", "cloud-model", "vehicle repair")

	if err := svc.indexPass(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	sent := fe.sent()
	// Prefixes; the local chat stays local (cloud embedder, no
	// cloud_for_local); the viewer's role may not use embeddings.
	if !strings.Contains(sent, "d: Buying advice") || strings.Contains(sent, "secrets") || strings.Contains(sent, "repair") {
		t.Fatalf("sent to the embedding model:\n%s", sent)
	}
	hits, err := svc.Search(ctx, u, "vehicle")
	if err != nil || len(hits) == 0 || hits[0].ID != cars.ID {
		t.Fatalf("hits: %+v %v", hits, err)
	}
	for _, h := range hits {
		if h.ID == secret.ID {
			t.Fatal("local chat found by meaning")
		}
	}
	if hits, _ = svc.Search(ctx, u, "compensation"); len(hits) == 0 || hits[0].ID != pay.ID {
		t.Fatalf("pay hits: %+v", hits)
	}
	if !strings.Contains(fe.sent(), "q: compensation") {
		t.Fatal("query prefix not used")
	}
	if hits, _ := svc.Search(ctx, viewer, "vehicle"); hits != nil {
		t.Fatal("viewer searched by meaning")
	}
	// A second pass embeds nothing new; a change is indexed again.
	before := len(fe.texts)
	if err := svc.indexPass(ctx, time.Minute); err != nil || len(fe.texts) != before {
		t.Fatalf("second pass embedded %d texts (%v)", len(fe.texts)-before, err)
	}
	time.Sleep(5 * time.Millisecond)
	cars.Title = "Car loans"
	if err := st.UpdateChat(ctx, cars); err != nil {
		t.Fatal(err)
	}
	if err := svc.indexPass(ctx, time.Minute); err != nil || !strings.Contains(fe.sent(), "d: Car loans") {
		t.Fatalf("change not indexed: %v", err)
	}
	// Usage is reported under "embeddings", outside the daily budget.
	used, err := st.UsageToday(ctx, u.ID)
	if err != nil || used != 0 {
		t.Fatalf("budget charged %d (%v)", used, err)
	}
}

func TestLocalContentWithCloudForLocal(t *testing.T) {
	ctx := context.Background()
	svc, st, fe := setup(t, config.Embeddings{CloudForLocal: true}, false)
	u := user(t, st, "viewer")
	c := &store.Chat{UserID: u.ID, Title: "automobile notes", Model: "local-model"}
	if err := st.CreateChat(ctx, c); err != nil {
		t.Fatal(err)
	}
	a := &store.ChatAttachment{UserID: u.ID, ChatID: c.ID, Name: "a.txt", MediaType: "text/plain", Data: []byte("x"), Text: strings.Repeat("The vehicle needs new tires. ", 200)}
	if err := st.CreateChatAttachment(ctx, a); err != nil {
		t.Fatal(err)
	}
	e, err := svc.Ensure(ctx, u, svc.AttachmentItem(a, c.Model))
	if err != nil || e == nil || e.Chunks != len(Passages(a.ID, a.Name, a.Text, false)) {
		t.Fatalf("ensure: %+v %v", e, err)
	}
	q, err := svc.Query(ctx, u, "car", true)
	if err != nil || q == nil {
		t.Fatalf("query: %v", err)
	}
	if sims := Similarities(q, e); len(sims) != e.Chunks || sims[0] <= 0 {
		t.Fatalf("sims %v", sims)
	}
	// Same text again: served from the store.
	n := len(fe.texts)
	if _, err := svc.Ensure(ctx, u, svc.AttachmentItem(a, c.Model)); err != nil || len(fe.texts) != n {
		t.Fatal("embedded again")
	}
}

func TestOffDoesNothing(t *testing.T) {
	var svc *Service
	if svc.On() || svc.Allowed(&store.User{Role: "admin"}) {
		t.Fatal("nil service on")
	}
	if q, err := svc.Query(context.Background(), &store.User{Role: "admin"}, "x", false); q != nil || err != nil {
		t.Fatal("nil service embedded")
	}
}
