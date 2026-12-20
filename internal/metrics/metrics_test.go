package metrics

import (
	"math"
	"strings"
	"testing"
)

func TestFormat(t *testing.T) {
	var b strings.Builder
	m := New(&b)
	m.Sample("x_total", Counter, "Things.\nCounted.", 3, "name", `say "hi"\now`)
	m.Sample("x_total", Counter, "ignored: declared once", 4.5, "name", "b")
	m.Sample("up", Gauge, "Up.", math.Inf(1))
	m.Histogram("lat_seconds", "Latency.", []float64{0.1, 1}, []int64{2, 5}, 6, 7.25, "backend", "a")
	m.Flush()
	want := `# HELP x_total Things.\nCounted.
# TYPE x_total counter
x_total{name="say \"hi\"\\now"} 3
x_total{name="b"} 4.5
# HELP up Up.
# TYPE up gauge
up +Inf
# HELP lat_seconds Latency.
# TYPE lat_seconds histogram
lat_seconds_bucket{backend="a",le="0.1"} 2
lat_seconds_bucket{backend="a",le="1"} 5
lat_seconds_bucket{backend="a",le="+Inf"} 6
lat_seconds_sum{backend="a"} 7.25
lat_seconds_count{backend="a"} 6
`
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}
