package blob

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzExtractNumeric feeds blobs the decoder accepts through every extraction mode.
// An extraction either fails or gives blobs that read back the points the source reads; it never panics.
func FuzzExtractNumeric(f *testing.F) {
	for _, seed := range numericFuzzSeeds(f) {
		f.Add(seed, uint8(0), 7)
	}

	f.Fuzz(func(t *testing.T, data []byte, pick uint8, pointsPerBlob int) {
		dec, err := NewNumericDecoder(data)
		if err != nil {
			return
		}
		blob, err := dec.Decode()
		if err != nil || blob.MetricCount() == 0 {
			return
		}

		ids := blob.MetricIDs()
		id := ids[int(pick)%len(ids)]
		if pointsPerBlob > 0 && blob.Len(id)/pointsPerBlob > 1<<12 {
			// Thousands of output blobs cost time and show nothing a few do not.
			pointsPerBlob = blob.Len(id)>>12 + 1
		}
		bs := NewBlobSet([]NumericBlob{blob}, nil)

		for _, mode := range []int{pointsPerBlob, ExtractPerSourceBlob, ExtractSingleBlob} {
			out, err := blob.ExtractMetric(id, mode)
			if err != nil {
				require.Nil(t, out)

				continue
			}

			want := extractSourcePoints(t, bs, extractReadID(id))
			back, err := DecodeBlobSet(out...)
			require.NoError(t, err)
			h, ok := back.NumericMetric(id)
			require.True(t, ok)
			require.Equal(t, want, extractPoints(&h))
		}
	})
}
