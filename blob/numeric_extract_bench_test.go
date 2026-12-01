package blob

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/format"
)

// extractBenchSet builds blobs of 30 points for each of 200 metrics, one point per second,
// with shared timestamps and the v2 layout: the shape a store of small blobs has before it is laid out again.
func extractBenchSet(b *testing.B, blobs int, valEnc format.EncodingType) BlobSet {
	b.Helper()
	const metrics, points = 200, 30
	rng := rand.New(rand.NewSource(1))
	cur := make([]float64, metrics)
	for m := range cur {
		cur[m] = 100 + rng.Float64()*900
	}

	encoded := make([][]byte, blobs)
	ts := make([]int64, points)
	vals := make([]float64, points)
	for k := range encoded {
		start := time.UnixMicro(handleTestStart).Add(time.Duration(k*points) * time.Second)
		enc, err := NewNumericEncoder(start, WithSharedTimestamps(), WithValueEncoding(valEnc))
		require.NoError(b, err)
		for i := range ts {
			ts[i] = start.UnixMicro() + int64(i)*1_000_000
		}
		for m := range metrics {
			for i := range vals {
				cur[m] += math.Round(rng.NormFloat64()*50) / 100
				vals[i] = math.Round(cur[m]*100) / 100
			}
			require.NoError(b, enc.StartMetricID(uint64(m+1), points))
			require.NoError(b, enc.AddDataPoints(ts, vals, nil))
			require.NoError(b, enc.EndMetric())
		}
		encoded[k], err = enc.Finish()
		require.NoError(b, err)
	}
	bs, err := DecodeBlobSet(encoded...)
	require.NoError(b, err)

	return bs
}

// BenchmarkExtractNumericMetric times the extraction of one metric from 96 blobs of 30 points in each mode,
// and reports the time per point and the size per point of what it writes.
func BenchmarkExtractNumericMetric(b *testing.B) {
	const blobs, points = 96, 30
	modes := []struct {
		name          string
		pointsPerBlob int
	}{
		{"points=200", 200},
		{"per-source", ExtractPerSourceBlob},
		{"single", ExtractSingleBlob},
	}

	for _, valEnc := range []format.EncodingType{format.TypeGorilla, format.TypeChimp, format.TypeALP} {
		bs := extractBenchSet(b, blobs, valEnc)
		for _, mode := range modes {
			b.Run(fmt.Sprintf("%s/%s", valEnc, mode.name), func(b *testing.B) {
				var out [][]byte
				var err error
				b.ReportAllocs()
				for b.Loop() {
					out, err = bs.ExtractNumericMetric(2, mode.pointsPerBlob)
				}
				require.NoError(b, err)

				size := 0
				for _, data := range out {
					size += len(data)
				}
				const total = blobs * points
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/total, "ns/pt")
				b.ReportMetric(float64(size)/total, "B/pt")
				b.ReportMetric(float64(len(out)), "blobs")
			})
		}
	}
}
