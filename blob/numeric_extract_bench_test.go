package blob

import (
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

// benchExtractModes times extract in each mode over a source of total points,
// and reports the time per point, the size per point and the number of blobs of what it writes.
// Per source blob every output blob is a copy; the encode variant writes the same blobs with the encoder.
func benchExtractModes(b *testing.B, total int, extract func(pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)) {
	modes := []struct {
		name          string
		pointsPerBlob int
		opts          []ExtractOption
	}{
		{"points=200", 200, nil},
		{"per-source", ExtractPerSourceBlob, nil},
		{"per-source-encode", ExtractPerSourceBlob, []ExtractOption{extractEncodeOnly()}},
		{"single", ExtractSingleBlob, nil},
	}
	for _, mode := range modes {
		b.Run(mode.name, func(b *testing.B) {
			var out [][]byte
			var err error
			b.ReportAllocs()
			for b.Loop() {
				out, err = extract(mode.pointsPerBlob, mode.opts...)
			}
			require.NoError(b, err)

			size := 0
			for _, data := range out {
				size += len(data)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(total), "ns/pt")
			b.ReportMetric(float64(size)/float64(total), "B/pt")
			b.ReportMetric(float64(len(out)), "blobs")
		})
	}
}

// BenchmarkExtractNumericMetric times the extraction of one metric from 96 blobs of 30 points in each mode.
func BenchmarkExtractNumericMetric(b *testing.B) {
	const blobs, points = 96, 30
	for _, valEnc := range []format.EncodingType{format.TypeGorilla, format.TypeChimp, format.TypeALP} {
		bs := extractBenchSet(b, blobs, valEnc)
		b.Run(valEnc.String(), func(b *testing.B) {
			benchExtractModes(b, blobs*points, func(pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
				return bs.ExtractNumericMetric(2, pointsPerBlob, opts...)
			})
		})
	}
}
