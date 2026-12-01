package blob

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/errs"
	"github.com/arloliu/mebo/format"
)

// fuzzExtractBothWays extracts by copying where the extraction can and by encoding everything, and checks that they agree:
// both fail with the same error, or copying succeeds and encoding fails on nothing but the size of its larger blob.
// It returns the two outputs, the copied one twice when it alone was written, and false when the extraction failed.
func fuzzExtractBothWays(t *testing.T, extract func(opts ...ExtractOption) ([][]byte, error)) ([2][][]byte, bool) {
	t.Helper()
	out, err := extract()
	encoded, encodeErr := extract(extractEncodeOnly())
	if err != nil {
		require.EqualError(t, encodeErr, err.Error(), "copying and encoding fail alike")
		require.Nil(t, out)
		require.Nil(t, encoded)

		return [2][][]byte{}, false
	}
	if encodeErr != nil {
		// The copy stands on the size of the blob it wrote; only the encoder's larger one can be refused.
		require.True(t, errors.Is(encodeErr, errs.ErrDecompressedSizeExceedsLimit) ||
			errors.Is(encodeErr, errs.ErrBlobSizeExceedsLimit), "encoding failed where copying succeeded: %v", encodeErr)
		require.Nil(t, encoded)
		encoded = out
	}

	return [2][][]byte{out, encoded}, true
}

// FuzzExtractNumeric feeds blobs the decoder accepts through every extraction mode,
// written by copying columns where the extraction can and by encoding everything.
// An extraction either fails or gives blobs that read back the points the source reads; it never panics.
// Copying never fails where encoding succeeds, and where both fail they give the same error.
// A copy may succeed where the encoder would write the points too large, and nowhere else.
func FuzzExtractNumeric(f *testing.F) {
	for i, seed := range numericFuzzSeeds(f) {
		f.Add(seed, uint8(0), 7, uint8(i))
	}
	compressions := []format.CompressionType{
		format.CompressionNone, format.CompressionZstd, format.CompressionS2, format.CompressionLZ4,
	}

	f.Fuzz(func(t *testing.T, data []byte, pick uint8, pointsPerBlob int, compress uint8) {
		blob, err := decodeNumericFuzz(NewNumericDecoder, data)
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

		// Compress the output as the input picks, which a copy takes over a column it did not encode.
		recompress := WithExtractEncoderOptions(
			WithTimestampCompression(compressions[compress%4]), WithValueCompression(compressions[compress/4%4]))

		for _, mode := range []int{pointsPerBlob, ExtractPerSourceBlob, ExtractSingleBlob} {
			both, ok := fuzzExtractBothWays(t, func(opts ...ExtractOption) ([][]byte, error) {
				return blob.ExtractMetric(id, mode, append(opts, recompress)...)
			})
			if !ok {
				continue
			}

			want := extractSourcePoints(t, bs, extractReadID(id))
			for _, written := range both {
				back, err := DecodeBlobSet(written...)
				require.NoError(t, err)
				h, ok := back.NumericMetric(id)
				require.True(t, ok)
				require.Equal(t, want, extractPoints(&h))
			}
		}

		requireFuzzExtractsNumericSet(t, blob, id, int(pick)%len(ids), pointsPerBlob)
	})
}

// requireFuzzExtractsNumericSet extracts the metric by its name, where the blob has names,
// and from a set that holds the blob twice, which repeats every timestamp and makes the start times be adjusted.
func requireFuzzExtractsNumericSet(t *testing.T, blob NumericBlob, id uint64, ord, pointsPerBlob int) {
	t.Helper()

	if names := blob.MetricNames(); len(names) > 0 {
		// The name of an entry may not be the first with its ID, so the points are those the blob reads by that name.
		single := NewBlobSet([]NumericBlob{blob}, nil)
		if h, ok := single.NumericMetricByName(names[ord]); ok {
			if out, err := blob.ExtractMetricByName(names[ord], pointsPerBlob); err == nil {
				back, err := DecodeBlobSet(out...)
				require.NoError(t, err)
				got, ok := back.NumericMetricByName(names[ord])
				require.True(t, ok)
				require.Equal(t, extractPoints(&h), extractPoints(&got))
			}
		}
	}

	twice := NewBlobSet([]NumericBlob{blob, blob}, nil)
	h, ok := twice.NumericMetric(id)
	if !ok {
		return
	}
	for _, mode := range []int{pointsPerBlob, ExtractPerSourceBlob} {
		out, err := twice.ExtractNumericMetric(id, mode)
		if err != nil {
			require.Nil(t, out)

			continue
		}
		back, err := DecodeBlobSet(out...)
		require.NoError(t, err)
		got, ok := back.NumericMetric(id)
		require.True(t, ok)
		require.Equal(t, extractPoints(&h), extractPoints(&got))
	}
}
