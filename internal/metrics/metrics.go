// Package metrics keeps process-wide counters and serves them in the
// Prometheus text format. It has no dependencies and holds no user data:
// labels are only ever route patterns, provider and model names from the
// configuration, tool names and fixed outcome words, so their number stays
// small however the server is used.
package metrics

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxSeries caps the label sets one metric keeps. Past it, new sets are
// counted under the label value "other" so a bug can't grow memory
// without bound.
const maxSeries = 2000

type kind int

const (
	counter kind = iota
	gauge
	histogram
)

type series struct {
	labels []string
	value  float64
	// histogram only
	counts []uint64
	sum    float64
}

type metric struct {
	name, help string
	kind       kind
	labelNames []string
	buckets    []float64

	mu     sync.Mutex
	series map[string]*series
}

func (m *metric) get(values []string) *series {
	if len(values) != len(m.labelNames) {
		panic("metrics: " + m.name + ": wrong number of label values")
	}
	key := strings.Join(values, "\x00")
	s := m.series[key]
	if s != nil {
		return s
	}
	if len(m.series) >= maxSeries {
		values = make([]string, len(m.labelNames))
		for i := range values {
			values[i] = "other"
		}
		key = strings.Join(values, "\x00")
		if s = m.series[key]; s != nil {
			return s
		}
	}
	s = &series{labels: append([]string(nil), values...)}
	if m.kind == histogram {
		s.counts = make([]uint64, len(m.buckets))
	}
	m.series[key] = s
	return s
}

// Registry holds metrics. Default is the one the server serves.
type Registry struct {
	mu      sync.Mutex
	metrics []*metric
	start   time.Time
}

func NewRegistry() *Registry { return &Registry{start: time.Now()} }

// Default is the process-wide registry.
var Default = NewRegistry()

func (r *Registry) add(name, help string, k kind, labels []string, buckets []float64) *metric {
	m := &metric{name: name, help: help, kind: k, labelNames: labels, buckets: buckets, series: map[string]*series{}}
	r.mu.Lock()
	r.metrics = append(r.metrics, m)
	r.mu.Unlock()
	return m
}

// Counter only goes up.
type Counter struct{ m *metric }

func (r *Registry) Counter(name, help string, labels ...string) *Counter {
	return &Counter{r.add(name, help, counter, labels, nil)}
}

// Add adds v (ignored when negative) to the series for the label values.
func (c *Counter) Add(v float64, labels ...string) {
	if v < 0 || math.IsNaN(v) {
		return
	}
	c.m.mu.Lock()
	c.m.get(labels).value += v
	c.m.mu.Unlock()
}

func (c *Counter) Inc(labels ...string) { c.Add(1, labels...) }

// Gauge goes up and down.
type Gauge struct{ m *metric }

func (r *Registry) Gauge(name, help string, labels ...string) *Gauge {
	return &Gauge{r.add(name, help, gauge, labels, nil)}
}

func (g *Gauge) Add(v float64, labels ...string) {
	g.m.mu.Lock()
	g.m.get(labels).value += v
	g.m.mu.Unlock()
}

func (g *Gauge) Set(v float64, labels ...string) {
	g.m.mu.Lock()
	g.m.get(labels).value = v
	g.m.mu.Unlock()
}

// Histogram counts observations into buckets.
type Histogram struct{ m *metric }

// DurationBuckets suit request latencies in seconds.
var DurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}

func (r *Registry) Histogram(name, help string, buckets []float64, labels ...string) *Histogram {
	b := append([]float64(nil), buckets...)
	sort.Float64s(b)
	return &Histogram{r.add(name, help, histogram, labels, b)}
}

func (h *Histogram) Observe(v float64, labels ...string) {
	if math.IsNaN(v) {
		return
	}
	h.m.mu.Lock()
	s := h.m.get(labels)
	for i, b := range h.m.buckets {
		if v <= b {
			s.counts[i]++
		}
	}
	s.value++ // count
	s.sum += v
	h.m.mu.Unlock()
}

// Since observes the seconds elapsed since t.
func (h *Histogram) Since(t time.Time, labels ...string) {
	h.Observe(time.Since(t).Seconds(), labels...)
}

// Write writes every metric in the Prometheus text exposition format,
// followed by a few Go runtime figures.
func (r *Registry) Write(w io.Writer) error {
	bw := bufio.NewWriter(w)
	r.mu.Lock()
	ms := append([]*metric(nil), r.metrics...)
	r.mu.Unlock()
	sort.Slice(ms, func(i, j int) bool { return ms[i].name < ms[j].name })
	for _, m := range ms {
		m.write(bw)
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	fmt.Fprintf(bw, "# HELP go_goroutines Goroutines that currently exist.\n# TYPE go_goroutines gauge\ngo_goroutines %d\n", runtime.NumGoroutine())
	fmt.Fprintf(bw, "# HELP go_memstats_heap_alloc_bytes Heap bytes allocated and in use.\n# TYPE go_memstats_heap_alloc_bytes gauge\ngo_memstats_heap_alloc_bytes %d\n", mem.HeapAlloc)
	fmt.Fprintf(bw, "# HELP go_memstats_sys_bytes Bytes obtained from the system.\n# TYPE go_memstats_sys_bytes gauge\ngo_memstats_sys_bytes %d\n", mem.Sys)
	fmt.Fprintf(bw, "# HELP go_gc_cycles_total Completed GC cycles.\n# TYPE go_gc_cycles_total counter\ngo_gc_cycles_total %d\n", mem.NumGC)
	fmt.Fprintf(bw, "# HELP process_start_time_seconds Start time of the process since the Unix epoch.\n# TYPE process_start_time_seconds gauge\nprocess_start_time_seconds %d\n", r.start.Unix())
	return bw.Flush()
}

func (m *metric) write(w *bufio.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.series) == 0 {
		return
	}
	typ := map[kind]string{counter: "counter", gauge: "gauge", histogram: "histogram"}[m.kind]
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", m.name, escapeHelp(m.help), m.name, typ)
	keys := make([]string, 0, len(m.series))
	for k := range m.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := m.series[k]
		if m.kind != histogram {
			fmt.Fprintf(w, "%s%s %s\n", m.name, labelText(m.labelNames, s.labels, "", ""), num(s.value))
			continue
		}
		for i, b := range m.buckets {
			fmt.Fprintf(w, "%s_bucket%s %d\n", m.name, labelText(m.labelNames, s.labels, "le", num(b)), s.counts[i])
		}
		fmt.Fprintf(w, "%s_bucket%s %s\n", m.name, labelText(m.labelNames, s.labels, "le", "+Inf"), num(s.value))
		fmt.Fprintf(w, "%s_sum%s %s\n", m.name, labelText(m.labelNames, s.labels, "", ""), num(s.sum))
		fmt.Fprintf(w, "%s_count%s %s\n", m.name, labelText(m.labelNames, s.labels, "", ""), num(s.value))
	}
}

func labelText(names, values []string, extraName, extraValue string) string {
	if len(names) == 0 && extraName == "" {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(n)
		b.WriteString(`="`)
		b.WriteString(escapeValue(values[i]))
		b.WriteByte('"')
	}
	if extraName != "" {
		if len(names) > 0 {
			b.WriteByte(',')
		}
		b.WriteString(extraName)
		b.WriteString(`="`)
		b.WriteString(extraValue)
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

var valueEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

func escapeValue(s string) string { return valueEscaper.Replace(s) }
func escapeHelp(s string) string  { return helpEscaper.Replace(s) }

func num(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}
