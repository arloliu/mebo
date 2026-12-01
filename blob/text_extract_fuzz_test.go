package blob

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/format"
)

// FuzzExtractText feeds text blobs the decoder accepts through every extraction mode,
// written by copying records where the extraction can and by encoding everything.
// An extraction either fails or gives blobs that read back the points the source reads; it never panics.
// Copying never fails where encoding succeeds, and where both fail they give the same error.
// A copy may succeed where the encoder would write the points too large, and nowhere else.
func FuzzExtractText(f *testing.F) {
	for i, seed := range textFuzzSeeds(f) {
		f.Add(seed, uint8(i), 7, uint8(i))
	}
	compressions := []format.CompressionType{
		format.CompressionNone, format.CompressionZstd, format.CompressionS2, format.CompressionLZ4,
	}

	f.Fuzz(func(t *testing.T, data []byte, pick uint8, pointsPerBlob int, compress uint8) {
		blob, err := decodeTextFuzz(NewTextDecoder, data)
		if err != nil || blob.MetricCount() == 0 {
			return
		}

		ids := blob.MetricIDs()
		id := ids[int(pick)%len(ids)]
		bs := NewBlobSet(nil, []TextBlob{blob})
		recompress := WithExtractTextEncoderOptions(WithTextDataCompression(compressions[compress%4]))

		for _, mode := range []int{pointsPerBlob, ExtractPerSourceBlob, ExtractSingleBlob} {
			both, ok := fuzzExtractBothWays(t, func(opts ...ExtractOption) ([][]byte, error) {
				return blob.ExtractMetric(id, mode, append(opts, recompress)...)
			})
			if !ok {
				continue
			}

			want := textPoints(bs.AllTexts(id))
			for _, written := range both {
				back, err := DecodeBlobSet(written...)
				require.NoError(t, err)
				require.Equal(t, want, textPoints(back.AllTexts(id)))
			}
		}

		// By name, where the blob has names: the points are those the blob reads by that name.
		if names := blob.MetricNames(); len(names) > 0 {
			name := names[int(pick)%len(ids)]
			if out, err := blob.ExtractMetricByName(name, pointsPerBlob); err == nil {
				back, err := DecodeBlobSet(out...)
				require.NoError(t, err)
				require.Equal(t, textPoints(bs.AllTextsByName(name)), textPoints(back.AllTextsByName(name)))
			}
		}

		// A set that holds the blob twice repeats every timestamp, which makes the start times be adjusted.
		twice := NewBlobSet(nil, []TextBlob{blob, blob})
		for _, mode := range []int{pointsPerBlob, ExtractPerSourceBlob} {
			out, err := twice.ExtractTextMetric(id, mode)
			if err != nil {
				require.Nil(t, out)

				continue
			}
			back, err := DecodeBlobSet(out...)
			require.NoError(t, err)
			require.Equal(t, textPoints(twice.AllTexts(id)), textPoints(back.AllTexts(id)))
		}
	})
}
