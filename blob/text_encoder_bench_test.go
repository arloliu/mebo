package blob

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/arloliu/mebo/format"
	"github.com/arloliu/mebo/internal/hash"
)

// BenchmarkTextEncoder_DeltaEncoding benchmarks delta encoding performance
// with different data sizes.
func BenchmarkTextEncoder_DeltaEncoding(b *testing.B) {
	blobTS := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	sizes := []struct {
		name  string
		count int
	}{
		{"10pts", 10},
		{"100pts", 100},
		{"1000pts", 1000},
	}

	for _, size := range sizes {
		b.Run(size.name, func(b *testing.B) {
			// Generate test data
			timestamps := make([]int64, size.count)
			values := make([]string, size.count)
			for i := range size.count {
				timestamps[i] = blobTS.Add(time.Duration(i) * time.Second).UnixMicro()
				values[i] = fmt.Sprintf("value%d", i)
			}

			metricID := hash.ID("test.metric")

			b.ReportAllocs()
			b.ResetTimer()

			for b.Loop() {
				encoder, _ := NewTextEncoder(blobTS,
					WithTextTimestampEncoding(format.TypeDelta),
					WithTextDataCompression(format.CompressionNone))

				_ = encoder.StartMetricID(metricID, size.count)

				for i := range size.count {
					_ = encoder.AddDataPoint(timestamps[i], values[i], "")
				}

				_ = encoder.EndMetric()
				_, _ = encoder.Finish()
			}
		})
	}
}

// BenchmarkTextEncoder_MetricNames times one whole text blob whose metrics are started by name:
// 256 metrics of 10 points each.
func BenchmarkTextEncoder_MetricNames(b *testing.B) {
	const (
		metrics = 256
		points  = 10
	)
	blobTS := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	names := make([]string, metrics)
	for m := range names {
		names[m] = "svid." + strconv.Itoa(m)
	}
	timestamps := make([]int64, points)
	values := make([]string, points)
	for i := range points {
		timestamps[i] = blobTS.Add(time.Duration(i) * time.Second).UnixMicro()
		values[i] = "value" + strconv.Itoa(i)
	}

	b.ReportAllocs()
	for b.Loop() {
		encoder, err := NewTextEncoder(blobTS,
			WithTextTimestampEncoding(format.TypeDelta),
			WithTextDataCompression(format.CompressionNone))
		if err != nil {
			b.Fatal(err)
		}
		for _, name := range names {
			if err := encoder.StartMetricName(name, points); err != nil {
				b.Fatal(err)
			}
			for i := range points {
				if err := encoder.AddDataPoint(timestamps[i], values[i], ""); err != nil {
					b.Fatal(err)
				}
			}
			if err := encoder.EndMetric(); err != nil {
				b.Fatal(err)
			}
		}
		if _, err := encoder.Finish(); err != nil {
			b.Fatal(err)
		}
	}
}
