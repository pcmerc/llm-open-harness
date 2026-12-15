package store

import (
	"context"
	"fmt"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// Where tokens were spent.
const (
	UsageChat = "chat"
	UsageCode = "code"
	// UsageSearch is embedding tokens: indexing and searching by meaning.
	UsageSearch = "search"
	// UsageVoice is speech input and read-aloud.
	UsageVoice = "voice"
)

// UsageEmbeddings is the model name embedding tokens are reported under.
const UsageEmbeddings = "embeddings"

// UsageTranscription and UsageSpeech are the model names voice tokens are
// reported under.
const (
	UsageTranscription = "transcription"
	UsageSpeech        = "speech"
	// UsageImages is the model name image generation is recorded under.
	UsageImages = "images"
)

// UsageEvent is the tokens one model request used.
type UsageEvent struct {
	UserID string
	// Model is the model's alias from the configuration.
	Model string
	// Source is UsageChat or UsageCode.
	Source     string
	Input      int // all input tokens, cached ones included
	Output     int
	CacheRead  int
	CacheWrite int
	// NoBudget leaves the tokens out of the user's daily budget: embedding
	// tokens cost far less than model tokens.
	NoBudget bool
}

// Used builds the UsageEvent for one model response.
func Used(userID, model, source string, u llm.Usage) UsageEvent {
	return UsageEvent{UserID: userID, Model: model, Source: source,
		Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens}
}

// RecordUsage adds one model request to the user's daily budget total and to
// the per-model usage report. A request that used no tokens is not counted.
func (s *Store) RecordUsage(ctx context.Context, e UsageEvent) error {
	if e.Input <= 0 && e.Output <= 0 {
		return nil
	}
	if !e.NoBudget {
		if err := s.AddUsage(ctx, e.UserID, e.Input+e.Output); err != nil {
			return err
		}
	}
	day := Day(time.Now())
	model := e.Model
	if model == "" {
		model = "unknown"
	}
	if len(model) > 200 {
		model = model[:200]
	}
	upd := func() (int64, error) {
		res, err := s.exec(ctx, `UPDATE usage_models SET requests=requests+1, input_tokens=input_tokens+?, output_tokens=output_tokens+?,
			cache_read_tokens=cache_read_tokens+?, cache_write_tokens=cache_write_tokens+? WHERE user_id=? AND day=? AND model=? AND source=?`,
			e.Input, e.Output, e.CacheRead, e.CacheWrite, e.UserID, day, model, e.Source)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	if n, err := upd(); err != nil || n > 0 {
		return err
	}
	_, err := s.exec(ctx, `INSERT INTO usage_models (user_id, day, model, source, requests, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens)
		VALUES (?,?,?,?,1,?,?,?,?)`, e.UserID, day, model, e.Source, e.Input, e.Output, e.CacheRead, e.CacheWrite)
	if isUniqueViolation(err) { // a concurrent insert won; add to it
		_, err = upd()
	}
	return err
}

// UsageQuery selects usage for a report. From and To are inclusive days
// (YYYY-MM-DD, UTC). Empty filters match everything.
type UsageQuery struct {
	From, To string
	UserID   string
	Model    string
	Source   string
	// By groups rows: "user", "model", "day" or "source".
	By string
}

// UsageRow is one group of a report, split by model so costs can be
// worked out per model.
type UsageRow struct {
	Key        string `json:"key"`
	Model      string `json:"model"`
	Requests   int64  `json:"requests"`
	Input      int64  `json:"input_tokens"`
	Output     int64  `json:"output_tokens"`
	CacheRead  int64  `json:"cache_read_tokens"`
	CacheWrite int64  `json:"cache_write_tokens"`
}

var usageGroups = map[string]string{"user": "user_id", "model": "model", "day": "day", "source": "source"}

// UsageReport sums usage by q.By and model.
func (s *Store) UsageReport(ctx context.Context, q UsageQuery) ([]UsageRow, error) {
	col, ok := usageGroups[q.By]
	if !ok {
		return nil, fmt.Errorf("unknown grouping %q", q.By)
	}
	where := `day>=? AND day<=?`
	args := []any{q.From, q.To}
	for _, f := range []struct{ col, v string }{{"user_id", q.UserID}, {"model", q.Model}, {"source", q.Source}} {
		if f.v != "" {
			where += ` AND ` + f.col + `=?`
			args = append(args, f.v)
		}
	}
	rows, err := s.query(ctx, `SELECT `+col+`, model, SUM(requests), SUM(input_tokens), SUM(output_tokens), SUM(cache_read_tokens), SUM(cache_write_tokens)
		FROM usage_models WHERE `+where+` GROUP BY `+col+`, model ORDER BY `+col+`, model`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var r UsageRow
		if q.By == "model" {
			var dup string
			err = rows.Scan(&r.Key, &dup, &r.Requests, &r.Input, &r.Output, &r.CacheRead, &r.CacheWrite)
			r.Model = r.Key
		} else {
			err = rows.Scan(&r.Key, &r.Model, &r.Requests, &r.Input, &r.Output, &r.CacheRead, &r.CacheWrite)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
