package server

import (
	"context"
	"encoding/csv"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/metrics"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestAdminUsage(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "done")}
	var s store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s); c != 201 {
		t.Fatalf("create: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "hi"}, nil); c != 202 {
		t.Fatalf("message: %d", c)
	}
	waitFor(t, e, s.ID, "run_finished", 0)

	bob, err := e.st.GetUserByEmail(ctx, "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.RecordUsage(ctx, store.Used(bob.ID, "fake-2", store.UsageChat, llm.Usage{InputTokens: 2_000_000, OutputTokens: 1000})); err != nil {
		t.Fatal(err)
	}
	read := 0.5
	e.srvCfg.Models = []config.ModelConfig{{Alias: "fake", Price: &config.Price{Input: 3, Output: 15, CacheRead: &read}}}

	type row struct {
		Key, Label  string
		Requests    int64
		Input       int64    `json:"input_tokens"`
		Output      int64    `json:"output_tokens"`
		Cost        *float64 `json:"cost"`
		CostPartial bool     `json:"cost_partial"`
	}
	var rep struct {
		From, To, By, Currency string
		Priced                 bool
		Unpriced               []string `json:"unpriced_models"`
		Rows                   []row
		Total                  row
	}
	if c := e.call(t, "alice", "GET", "/v1/admin/usage", nil, nil); c != 403 {
		t.Fatalf("operator: %d", c)
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/usage?by=model", nil, &rep); c != 200 {
		t.Fatalf("report: %d", c)
	}
	today := store.Day(time.Now())
	if rep.To != today || rep.Currency != "USD" || !rep.Priced || len(rep.Rows) != 2 {
		t.Fatalf("report: %+v", rep)
	}
	// Biggest first: bob's unpriced chat tokens, then alice's priced code run.
	big, run := rep.Rows[0], rep.Rows[1]
	if big.Key != "fake-2" || big.Cost != nil || !big.CostPartial || len(rep.Unpriced) != 1 || rep.Unpriced[0] != "fake-2" {
		t.Fatalf("unpriced row: %+v %v", big, rep.Unpriced)
	}
	if run.Key != "fake" || run.Requests != 1 || run.Input != 10 || run.Output != 5 || run.Cost == nil || *run.Cost != 0.0001 {
		t.Fatalf("priced row: %+v", run)
	}
	if rep.Total.Requests != 2 || !rep.Total.CostPartial || rep.Total.Cost == nil {
		t.Fatalf("total: %+v", rep.Total)
	}

	if c := e.call(t, "admin", "GET", "/v1/admin/usage?by=user&source=chat", nil, &rep); c != 200 || len(rep.Rows) != 1 || rep.Rows[0].Label != "bob@example.com" {
		t.Fatalf("by user, chat only: %d %+v", c, rep.Rows)
	}
	for _, q := range []string{"by=email", "from=yesterday", "from=2026-01-02&to=2026-01-01", "from=2020-01-01&to=2026-01-01", "source=web"} {
		if c := e.call(t, "admin", "GET", "/v1/admin/usage?"+q, nil, nil); c != 400 {
			t.Errorf("%s: %d, want 400", q, c)
		}
	}

	// CSV, with a formula-looking label neutralised.
	if err := e.st.RecordUsage(ctx, store.Used(bob.ID, "=cmd|' /C calc'!A0", store.UsageCode, llm.Usage{InputTokens: 1, OutputTokens: 1})); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/admin/usage?by=model&format=csv", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["admin"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/csv") || !strings.Contains(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("csv: %d %v", resp.StatusCode, resp.Header)
	}
	recs, err := csv.NewReader(strings.NewReader(string(body))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if recs[0][0] != "model" || recs[0][6] != "estimated_cost_usd" || recs[len(recs)-1][0] != "total" {
		t.Fatalf("csv: %q", recs)
	}
	for _, r := range recs {
		if strings.HasPrefix(r[0], "=") {
			t.Fatalf("formula cell not neutralised: %q", r[0])
		}
	}

	// HTTP metrics are labelled by route pattern, never by ids in the path.
	var b strings.Builder
	_ = metrics.Default.Write(&b)
	out := b.String()
	if !strings.Contains(out, `harness_http_requests_total{route="/v1/admin/usage",method="GET",code="200"}`) ||
		!strings.Contains(out, `route="/v1/sessions/{id}/messages"`) || strings.Contains(out, s.ID) {
		t.Fatalf("http metrics:\n%s", out)
	}
	if !strings.Contains(out, `harness_runs_total{kind="code",outcome="ok"}`) {
		t.Fatal("code run not counted")
	}
}
