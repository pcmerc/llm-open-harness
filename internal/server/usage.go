package server

import (
	"encoding/csv"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// maxUsageDays bounds one usage report.
const maxUsageDays = 366

// usageRow is one line of the admin usage report.
type usageRow struct {
	Key        string   `json:"key"`
	Label      string   `json:"label"`
	Requests   int64    `json:"requests"`
	Input      int64    `json:"input_tokens"`
	Output     int64    `json:"output_tokens"`
	CacheRead  int64    `json:"cache_read_tokens"`
	CacheWrite int64    `json:"cache_write_tokens"`
	Cost       *float64 `json:"cost"`
	// CostPartial: some of the row's tokens are for models with no price.
	CostPartial bool `json:"cost_partial,omitempty"`
}

type usageReport struct {
	From     string     `json:"from"`
	To       string     `json:"to"`
	By       string     `json:"by"`
	Currency string     `json:"currency"`
	Priced   bool       `json:"priced"`
	Unpriced []string   `json:"unpriced_models"`
	Rows     []usageRow `json:"rows"`
	Total    usageRow   `json:"total"`
}

// prices maps each priced model alias (and embeddings) to its price.
func (s *Server) prices() map[string]*config.Price {
	prices := map[string]*config.Price{}
	for _, m := range s.Cfg.Models {
		if m.Price != nil {
			prices[m.Alias] = m.Price
		}
	}
	if p := s.Cfg.Embeddings.Price; p != nil {
		prices[store.UsageEmbeddings] = p
	}
	if p := s.Cfg.Voice.Transcription.Price; p != nil {
		prices[store.UsageTranscription] = p
	}
	if p := s.Cfg.Voice.Speech.Price; p != nil {
		prices[store.UsageSpeech] = p
	}
	if p := s.Cfg.Images.Price; p != nil {
		prices[store.UsageImages] = p
	}
	return prices
}

// cost is the estimated cost of tokens at price p, per million tokens.
// Input covers all input tokens; cached ones are charged at their own rate.
func cost(p *config.Price, r store.UsageRow) float64 {
	read, write := p.Input, p.Input
	if p.CacheRead != nil {
		read = *p.CacheRead
	}
	if p.CacheWrite != nil {
		write = *p.CacheWrite
	}
	uncached := max(r.Input-r.CacheRead-r.CacheWrite, 0)
	return (float64(uncached)*p.Input + float64(r.CacheRead)*read + float64(r.CacheWrite)*write + float64(r.Output)*p.Output) / 1e6
}

// adminUsage reports token usage by user, model, day or source over a range
// of days, as JSON or CSV.
func (s *Server) adminUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	today := time.Now().UTC()
	to, from := today, today.AddDate(0, 0, -29)
	var err error
	if v := q.Get("to"); v != "" {
		if to, err = time.Parse(time.DateOnly, v); err != nil {
			writeErr(w, 400, "to must be a date (YYYY-MM-DD)")
			return
		}
	}
	if v := q.Get("from"); v != "" {
		if from, err = time.Parse(time.DateOnly, v); err != nil {
			writeErr(w, 400, "from must be a date (YYYY-MM-DD)")
			return
		}
	} else if q.Get("to") != "" {
		from = to.AddDate(0, 0, -29)
	}
	if to.Before(from) {
		writeErr(w, 400, "from must not be after to")
		return
	}
	if to.Sub(from) > maxUsageDays*24*time.Hour {
		writeErr(w, 400, "a report covers at most 366 days")
		return
	}
	by := q.Get("by")
	if by == "" {
		by = "user"
	}
	source := q.Get("source")
	if source != "" && source != store.UsageChat && source != store.UsageCode && source != store.UsageSearch && source != store.UsageVoice {
		writeErr(w, 400, "source must be chat, code, search or voice")
		return
	}
	sq := store.UsageQuery{From: store.Day(from), To: store.Day(to), By: by, UserID: q.Get("user"), Model: q.Get("model"), Source: source}
	if _, ok := map[string]bool{"user": true, "model": true, "day": true, "source": true}[by]; !ok {
		writeErr(w, 400, "by must be user, model, day or source")
		return
	}
	raw, err := s.Store.UsageReport(r.Context(), sq)
	if err != nil {
		s.internal(w, r, err)
		return
	}

	prices := s.prices()
	labels := map[string]string{}
	if by == "user" {
		us, err := s.Store.ListUsers(r.Context())
		if err != nil {
			s.internal(w, r, err)
			return
		}
		for _, u := range us {
			labels[u.ID] = u.Email
		}
	}
	rep := usageReport{From: sq.From, To: sq.To, By: by, Currency: s.Cfg.Usage.Currency, Priced: len(prices) > 0, Unpriced: []string{}, Rows: []usageRow{}}
	unpriced := map[string]bool{}
	idx := map[string]int{}
	add := func(dst *usageRow, x store.UsageRow) {
		dst.Requests += x.Requests
		dst.Input += x.Input
		dst.Output += x.Output
		dst.CacheRead += x.CacheRead
		dst.CacheWrite += x.CacheWrite
		if !rep.Priced {
			return
		}
		if p := prices[x.Model]; p != nil {
			c := cost(p, x)
			if dst.Cost == nil {
				dst.Cost = new(float64)
			}
			*dst.Cost += c
		} else if x.Input+x.Output > 0 {
			dst.CostPartial = true
			unpriced[x.Model] = true
		}
	}
	for _, x := range raw {
		i, ok := idx[x.Key]
		if !ok {
			label := x.Key
			if l, ok := labels[x.Key]; ok {
				label = l
			}
			rep.Rows = append(rep.Rows, usageRow{Key: x.Key, Label: label})
			i = len(rep.Rows) - 1
			idx[x.Key] = i
		}
		add(&rep.Rows[i], x)
		add(&rep.Total, x)
	}
	for m := range unpriced {
		rep.Unpriced = append(rep.Unpriced, m)
	}
	sort.Strings(rep.Unpriced)
	round := func(c *float64) {
		if c != nil {
			*c = math.Round(*c*10000) / 10000
		}
	}
	for i := range rep.Rows {
		round(rep.Rows[i].Cost)
	}
	round(rep.Total.Cost)
	if by != "day" {
		// Biggest first, as people read a usage report.
		sort.SliceStable(rep.Rows, func(i, j int) bool {
			return rep.Rows[i].Input+rep.Rows[i].Output > rep.Rows[j].Input+rep.Rows[j].Output
		})
	}
	if q.Get("format") == "csv" {
		writeUsageCSV(w, rep)
		return
	}
	writeJSON(w, 200, rep)
}

// writeUsageCSV writes the report as CSV. Cells that a spreadsheet would
// run as a formula are quoted with a leading apostrophe.
func writeUsageCSV(w http.ResponseWriter, rep usageReport) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="usage-`+rep.By+`-`+rep.From+`-`+rep.To+`.csv"`)
	cw := csv.NewWriter(w)
	head := []string{rep.By, "requests", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens"}
	if rep.Priced {
		head = append(head, "estimated_cost_"+strings.ToLower(rep.Currency))
	}
	_ = cw.Write(head)
	line := func(label string, x usageRow) {
		rec := []string{safeCell(label), itoa(x.Requests), itoa(x.Input), itoa(x.Output), itoa(x.CacheRead), itoa(x.CacheWrite)}
		if rep.Priced {
			c := ""
			if x.Cost != nil {
				c = strconv.FormatFloat(*x.Cost, 'f', 4, 64)
			}
			rec = append(rec, c)
		}
		_ = cw.Write(rec)
	}
	for _, x := range rep.Rows {
		line(x.Label, x)
	}
	line("total", rep.Total)
	cw.Flush()
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func safeCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
