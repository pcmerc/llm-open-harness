package chat

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func reqText(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		for _, c := range m.Content {
			b.WriteString(c.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

func TestCompactRatio(t *testing.T) {
	r := &Runner{CompactionRatio: 0.75}
	for _, c := range []struct{ own, want float64 }{{0, 0.75}, {0.5, 0.5}, {0.9, 0.75}, {0.1, 0.3}} {
		if got := r.CompactRatio(&store.Chat{CompactAt: c.own}); got != c.want {
			t.Errorf("own %v: got %v, want %v", c.own, got, c.want)
		}
	}
	if got := (&Runner{}).ServerRatio(); got != DefaultCompactionRatio {
		t.Errorf("default ratio %v", got)
	}
}

func TestAutoCompactAndBranches(t *testing.T) {
	e := setup(t)
	long := func(tag string) string { return tag + " " + strings.Repeat("lorem ipsum ", 330) } // ~1000 tokens
	var parent string
	var first *store.ChatMessage
	for i, tag := range []string{"ONE", "TWO", "THREE"} {
		u := e.say(t, parent, long(tag+"-Q"))
		if i == 0 {
			first = u
		}
		e.prov.resps = []*llm.Response{text(long(tag + "-A"))}
		parent = e.answer(t, u).ID
	}
	// Only now does the prompt pass the compaction point.
	e.model.ContextWindow = 14000
	e.r.CompactionRatio = 0.3
	before := len(e.prov.reqs)
	q := e.say(t, parent, "FOUR-Q what now?")
	e.prov.resps = []*llm.Response{text("SUMMARY-1 the user asked ONE and TWO"), text("answer four")}
	e.events = nil
	ans := e.answer(t, q)
	if ans.Status != store.ChatDone {
		t.Fatalf("status %s: %s", ans.Status, ans.Error)
	}
	reqs := e.prov.reqs[before:]
	if len(reqs) != 2 || reqs[0].System != chatSummarizerPrompt {
		t.Fatalf("want a summary call then the answer, got %d calls", len(reqs))
	}
	if s := reqText(reqs[0]); !strings.Contains(s, "ONE-Q") || !strings.Contains(s, "TWO-A") || strings.Contains(s, "THREE-Q") {
		t.Errorf("summarized the wrong messages: %.200q", s)
	}
	sent := reqText(reqs[1])
	if !strings.Contains(sent, "SUMMARY-1") || strings.Contains(sent, "ONE-Q") || strings.Contains(sent, "TWO-A") ||
		!strings.Contains(sent, "THREE-Q") || !strings.Contains(sent, "FOUR-Q") {
		t.Errorf("answer request: %.300q", sent)
	}
	compacted := false
	for _, ev := range e.events {
		compacted = compacted || strings.HasPrefix(ev, "compacted ")
	}
	if !compacted {
		t.Error("no compacted event")
	}

	// Editing the first message starts a branch the summary doesn't cover.
	edit := e.say(t, first.ParentID, "ONE-Q edited")
	e.prov.resps = []*llm.Response{text("edited answer")}
	n := len(e.prov.reqs)
	e.answer(t, edit)
	if s := reqText(e.prov.reqs[n]); strings.Contains(s, "SUMMARY-1") {
		t.Error("summary sent on a branch it doesn't cover")
	}

	// A summarizer failure falls back to dropping the oldest messages.
	e2 := setup(t)
	parent = ""
	for _, tag := range []string{"A", "B", "C"} {
		u := e2.say(t, parent, long(tag+"-Q"))
		e2.prov.resps = []*llm.Response{text(long(tag + "-A"))}
		parent = e2.answer(t, u).ID
	}
	e2.model.ContextWindow = 14000
	e2.r.CompactionRatio = 0.3
	e2.prov.resps = []*llm.Response{text(""), text("still answered")}
	if a := e2.answer(t, e2.say(t, parent, "D-Q")); a.Status != store.ChatDone {
		t.Fatalf("status %s: %s", a.Status, a.Error)
	}
	all, _ := e2.st.ListChatMessages(context.Background(), e2.chat.ID)
	var ids []string
	for _, m := range all {
		ids = append(ids, m.ID)
	}
	if s, _ := e2.st.ChatSummaryFor(context.Background(), e2.chat.ID, ids); s != nil {
		t.Error("a failed summary was stored")
	}
}

func TestChatContextAndCompactNow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var parent string
	for _, tag := range []string{"ONE", "TWO", "THREE"} {
		u := e.say(t, parent, tag+"-Q")
		e.prov.resps = []*llm.Response{text(tag + "-A")}
		parent = e.answer(t, u).ID
	}
	if err := e.st.SetChatLeaf(ctx, e.chat.ID, parent); err != nil {
		t.Fatal(err)
	}
	e.chat.CurrentLeaf = parent
	u, err := e.r.Context(ctx, e.chat, e.user, e.model, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !u.CanCompact || u.CompactedBefore || u.Window != e.model.ContextWindow || u.Reserve != e.model.MaxTokens || u.Tokens <= 0 {
		t.Fatalf("context: %+v", u)
	}
	byName := map[string]int{}
	for _, c := range u.Categories {
		byName[c.Name] = c.Tokens
	}
	if byName["Your messages"] <= 0 || byName["Answers"] <= 0 || byName["System prompt"] <= 0 {
		t.Errorf("categories %v", byName)
	}
	if len(u.Items.Tools) == 0 {
		t.Error("no tools itemized")
	}

	// Busy: an answer holds the lease.
	if err := e.st.StartChatRun(ctx, e.chat.ID, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.r.CompactNow(ctx, e.chat, e.user, e.model, nil); !errors.Is(err, store.ErrChatBusy) {
		t.Fatalf("busy: %v", err)
	}
	_ = e.st.EndChatRun(ctx, e.chat.ID)

	e.prov.resps = []*llm.Response{text("SUM of ONE")}
	sum, err := e.r.CompactNow(ctx, e.chat, e.user, e.model, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Messages != 2 || sum.Summary != "SUM of ONE" {
		t.Errorf("summary %+v", sum)
	}
	if c, _ := e.st.GetChat(ctx, e.chat.ID); c.Running {
		t.Error("lease not released")
	}
	u, err = e.r.Context(ctx, e.chat, e.user, e.model, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !u.CompactedBefore || u.SummarizedMessages != 2 || u.CanCompact {
		t.Errorf("after: %+v", u)
	}
	if _, err := e.r.CompactNow(ctx, e.chat, e.user, e.model, nil); !errors.Is(err, ErrNothingToCompact) {
		t.Errorf("again: %v", err)
	}
	// The summary is sealed like messages: stored, it reads back.
	got, err := e.st.ChatSummaryFor(ctx, e.chat.ID, []string{"x", sum.ThroughID})
	if err != nil || got == nil || got.Summary != "SUM of ONE" {
		t.Errorf("read back %+v %v", got, err)
	}
}

func TestTranscriptKeepsNewest(t *testing.T) {
	msgs := []llm.Message{
		llm.TextMessage(llm.RoleUser, strings.Repeat("old ", 500)),
		llm.TextMessage(llm.RoleAssistant, "newest answer"),
	}
	s := transcript("prev summary", msgs, 400)
	if !strings.Contains(s, "prev summary") || !strings.Contains(s, "newest answer") || !strings.Contains(s, "[earlier messages omitted]") || strings.Contains(s, "old old") {
		t.Errorf("transcript %q", s)
	}
}
