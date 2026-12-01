package blob

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// BenchmarkExtractTextMetric times the extraction of one text metric from 96 blobs of 30 points in each mode.
func BenchmarkExtractTextMetric(b *testing.B) {
	const blobs, metrics, points = 96, 20, 30
	encoded := make([][]byte, blobs)
	for k := range encoded {
		start := time.UnixMicro(handleTestStart).Add(time.Duration(k*points) * time.Second)
		enc, err := NewTextEncoder(start)
		require.NoError(b, err)
		for m := range metrics {
			require.NoError(b, enc.StartMetricID(uint64(m+1), points))
			for i := range points {
				ts := start.UnixMicro() + int64(i)*1_000_000
				require.NoError(b, enc.AddDataPoint(ts, fmt.Sprintf("state-%d", (k+i*m)%9), ""))
			}
			require.NoError(b, enc.EndMetric())
		}
		encoded[k], err = enc.Finish()
		require.NoError(b, err)
	}
	bs, err := DecodeBlobSet(encoded...)
	require.NoError(b, err)

	benchExtractModes(b, blobs*points, func(pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
		return bs.ExtractTextMetric(2, pointsPerBlob, opts...)
	})
}
