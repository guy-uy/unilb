// Package metrics writes numbers in the Prometheus text format, the one
// Prometheus, Grafana Agent, VictoriaMetrics and others read:
//
//	# HELP unilb_backend_requests_total Requests sent to the backend.
//	# TYPE unilb_backend_requests_total counter
//	unilb_backend_requests_total{backend="web-1",route=""} 1234
//
// It's a few lines, so UniLB needs no metrics library.
package metrics

import (
	"bufio"
	"io"
	"math"
	"strconv"
	"strings"
)

// ContentType is what the HTTP answer must say it contains.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// Writer writes one scrape. All samples of a metric must be written one
// after the other: write each metric for every backend before the next.
type Writer struct {
	w        *bufio.Writer
	declared map[string]bool
}

// New starts a scrape; call Flush when done.
func New(w io.Writer) *Writer {
	return &Writer{w: bufio.NewWriter(w), declared: map[string]bool{}}
}

// Flush writes out what is buffered.
func (m *Writer) Flush() error { return m.w.Flush() }

// Kinds of metric.
const (
	Counter = "counter" // only goes up (until a restart)
	Gauge   = "gauge"   // goes up and down
)

// Sample writes one value. labels are name, value pairs.
func (m *Writer) Sample(name, kind, help string, value float64, labels ...string) {
	m.declare(name, kind, help)
	m.line(name, labels, value)
}

// Histogram writes a histogram: cumulative[i] counts observations of at most
// bounds[i]; count is all of them, sum their total.
func (m *Writer) Histogram(name, help string, bounds []float64, cumulative []int64, count int64, sum float64, labels ...string) {
	m.declare(name, "histogram", help)
	for i, b := range bounds {
		m.line(name+"_bucket", append(labels[:len(labels):len(labels)], "le", format(b)), float64(cumulative[i]))
	}
	m.line(name+"_bucket", append(labels[:len(labels):len(labels)], "le", "+Inf"), float64(count))
	m.line(name+"_sum", labels, sum)
	m.line(name+"_count", labels, float64(count))
}

// put writes s. A bufio.Writer remembers its first error and Flush
// returns it, so the errors of single writes can be ignored.
func (m *Writer) put(s string) { _, _ = m.w.WriteString(s) }

func (m *Writer) declare(name, kind, help string) {
	if m.declared[name] {
		return
	}
	m.declared[name] = true
	m.put("# HELP " + name + " " + strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(help) + "\n")
	m.put("# TYPE " + name + " " + kind + "\n")
}

var escape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func (m *Writer) line(name string, labels []string, value float64) {
	m.put(name)
	if len(labels) > 0 {
		m.put("{")
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				m.put(",")
			}
			m.put(labels[i] + `="` + escape.Replace(labels[i+1]) + `"`)
		}
		m.put("}")
	}
	m.put(" " + format(value) + "\n")
}

func format(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}
