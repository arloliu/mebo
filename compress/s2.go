package compress

import (
	"fmt"

	"github.com/arloliu/mebo/errs"
	"github.com/klauspost/compress/s2"
)

type S2Compressor struct{}

var _ Codec = (*S2Compressor)(nil)

// NewS2Compressor creates a new S2 compressor.
//
// Returns:
//   - S2Compressor: New S2 compressor instance
func NewS2Compressor() S2Compressor {
	return S2Compressor{}
}

// Compress compresses the input data using S2 compression.
//
// Parameters:
//   - data: Input data to compress
//
// Returns:
//   - []byte: Compressed data (nil if input is empty)
//   - error: ErrDecompressedSizeExceedsLimit if data is over 128 MiB, the most Decompress restores
func (c S2Compressor) Compress(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if err := checkCompressInput(data); err != nil {
		return nil, err
	}

	return s2.Encode(nil, data), nil //nolint:staticcheck // S2 is part of mebo's wire format; minlz is a different format
}

// Decompress decompresses the input data using S2 decompression.
//
// Parameters:
//   - data: Compressed data to decompress
//
// Returns:
//   - []byte: Decompressed data (nil if input is empty)
//   - error: Decompression error if data is corrupted or decompressed size exceeds 128MB
func (c S2Compressor) Decompress(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}

	decodedLen, err := s2.DecodedLen(data)
	if err != nil {
		return nil, fmt.Errorf("s2: invalid frame header: %w", err)
	}

	if decodedLen > maxDecompressSize {
		return nil, fmt.Errorf("%w: s2 decoded size %d exceeds limit %d", errs.ErrDecompressedSizeExceedsLimit, decodedLen, maxDecompressSize)
	}

	return s2.Decode(nil, data)
}
