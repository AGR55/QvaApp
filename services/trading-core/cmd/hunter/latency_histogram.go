package main

import (
	"fmt"
	"io"
	"sync/atomic"
)

var hunterLatencyBounds = []int64{
	10, 25, 50, 100, 250, 500, 1000, 2000, 5000, 10000, 30000,
}

// latencyHistogram acumula observaciones en buckets Prometheus. Los buckets
// son acumulativos: Observe incrementa todos los límites >= al valor.
type latencyHistogram struct {
	bounds  []int64
	buckets []atomic.Uint64
	count   atomic.Uint64
	sum     atomic.Uint64
}

func newLatencyHistogram() latencyHistogram {
	return latencyHistogram{
		bounds:  hunterLatencyBounds,
		buckets: make([]atomic.Uint64, len(hunterLatencyBounds)),
	}
}

func (histogram *latencyHistogram) Observe(value int64) {
	if histogram == nil || len(histogram.buckets) == 0 {
		return
	}
	if value < 0 {
		value = 0
	}
	histogram.count.Add(1)
	histogram.sum.Add(uint64(value))
	for index, bound := range histogram.bounds {
		if value <= bound {
			histogram.buckets[index].Add(1)
		}
	}
}

func (histogram *latencyHistogram) Snapshot() (buckets []uint64, count, sum uint64) {
	if histogram == nil {
		return nil, 0, 0
	}
	buckets = make([]uint64, len(histogram.buckets))
	for index := range histogram.buckets {
		buckets[index] = histogram.buckets[index].Load()
	}
	return buckets, histogram.count.Load(), histogram.sum.Load()
}

func writeLatencyHistogram(
	writer io.Writer,
	name, help string,
	histogram *latencyHistogram,
) {
	if histogram == nil {
		return
	}
	fmt.Fprintf(writer, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	for index, bound := range histogram.bounds {
		fmt.Fprintf(writer, "%s_bucket{le=\"%d\"} %d\n",
			name, bound, histogram.buckets[index].Load())
	}
	fmt.Fprintf(writer, "%s_bucket{le=\"+Inf\"} %d\n", name, histogram.count.Load())
	fmt.Fprintf(writer, "%s_sum %d\n", name, histogram.sum.Load())
	fmt.Fprintf(writer, "%s_count %d\n", name, histogram.count.Load())
}
