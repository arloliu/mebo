package blob

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/errs"
	"github.com/arloliu/mebo/format"
	"github.com/arloliu/mebo/internal/arch"
	"github.com/arloliu/mebo/internal/hash"
	"github.com/arloliu/mebo/section"
)

// ==============================================================================
// Helper Functions

func createTestEncoder(t *testing.T) *NumericEncoder {
	encoder, err := NewNumericEncoder(time.Now())
	require.NoError(t, err)
	require.NotNil(t, encoder)

	return encoder
}

// ==============================================================================
// Encoder Tests
// ==============================================================================

func TestNewNumericEncoder(t *testing.T) {
	startTime := time.Now()

	t.Run("ValidConfiguration", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime)
		require.NoError(t, err)
		require.NotNil(t, encoder)
		require.Equal(t, 0, encoder.MetricCount()) // No metrics added yet
		require.Equal(t, uint64(0), encoder.curMetricID)
		require.Equal(t, 0, encoder.claimed)
		require.Len(t, encoder.indexEntries, 0)
		require.Equal(t, initialIndexCapacity, cap(encoder.indexEntries)) // Initial capacity is 16
	})

	t.Run("DynamicGrowth", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime)
		require.NoError(t, err)
		require.NotNil(t, encoder)
		require.Equal(t, 0, encoder.MetricCount())

		// After adding metrics, count should reflect actual metrics
		// (This is tested in other test cases)
	})

	t.Run("NegativeMetricCount", func(t *testing.T) {
		// No longer relevant - removed metricCount parameter
		// Dynamic growth handles all valid cases
	})

	t.Run("TooManyMetrics", func(t *testing.T) {
		// Test will be added later to check MaxMetricCount limit
		// during StartMetric* operations
	})

	t.Run("WithOptions", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime,
			WithTimestampEncoding(format.TypeDelta),
			WithValueEncoding(format.TypeRaw),
			WithTimestampCompression(format.CompressionNone),
			WithValueCompression(format.CompressionNone))
		require.NoError(t, err)
		require.NotNil(t, encoder)
	})
}

func TestNumericEncoder_StartMetricID(t *testing.T) {
	encoder := createTestEncoder(t)

	t.Run("ValidStart", func(t *testing.T) {
		err := encoder.StartMetricID(123, 10)
		require.NoError(t, err)
		require.Equal(t, uint64(123), encoder.curMetricID)
		require.Equal(t, 10, encoder.claimed)
	})

	t.Run("MetricAlreadyStarted", func(t *testing.T) {
		encoder := createTestEncoder(t)
		// First start should succeed
		err := encoder.StartMetricID(456, 5)
		require.NoError(t, err)

		// Second start should fail
		err = encoder.StartMetricID(789, 3)
		require.Error(t, err)
		require.Contains(t, err.Error(), "already started")
	})

	t.Run("ZeroMetricID", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.StartMetricID(0, 5)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid metric ID")
	})

	t.Run("InvalidDataPointsCount", func(t *testing.T) {
		encoder := createTestEncoder(t)
		// Zero data points
		err := encoder.StartMetricID(123, 0)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid number of data points")

		// Negative data points
		err = encoder.StartMetricID(124, -1)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid number of data points")

		// Too many data points (> uint16 max)
		err = encoder.StartMetricID(125, 70000)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid number of data points")
	})

	t.Run("ExceedMaxMetricCount", func(t *testing.T) {
		// Test that exceeding MaxMetricCount (65536) is rejected
		encoder := createTestEncoder(t)

		// Add MaxMetricCount metrics successfully
		// (This would take too long, so we'll just test the logic)
		// Instead, verify the error message format

		// Simulate having MaxMetricCount metrics already added
		for range MaxMetricCount {
			encoder.indexEntries = append(encoder.indexEntries, section.NumericIndexEntry{})
		}

		// Next metric should fail
		err := encoder.StartMetricID(uint64(MaxMetricCount+1), 1)
		require.Error(t, err)
		require.Contains(t, err.Error(), "metric count exceeded")
		require.Contains(t, err.Error(), "65536") // MaxMetricCount
	})
}

func TestNumericEncoder_StartMetricName(t *testing.T) {
	encoder := createTestEncoder(t)

	t.Run("ValidMetricName", func(t *testing.T) {
		err := encoder.StartMetricName("cpu.usage", 5)
		require.NoError(t, err)
		require.NotEqual(t, uint64(0), encoder.curMetricID)
		require.Equal(t, 5, encoder.claimed)
	})

	t.Run("SameNameGeneratesSameID", func(t *testing.T) {
		encoder1 := createTestEncoder(t)
		encoder2 := createTestEncoder(t)

		err := encoder1.StartMetricName("memory.usage", 3)
		require.NoError(t, err)
		id1 := encoder1.curMetricID

		err = encoder2.StartMetricName("memory.usage", 3)
		require.NoError(t, err)
		id2 := encoder2.curMetricID

		require.Equal(t, id1, id2)
	})
}

func TestNumericEncoder_AddDataPoint(t *testing.T) {
	encoder := createTestEncoder(t)

	t.Run("NoMetricStarted", func(t *testing.T) {
		e := createTestEncoder(t)
		err := e.AddDataPoint(time.Now().UnixMicro(), 42.5, "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "too many data points")
	})

	t.Run("ValidDataPoint", func(t *testing.T) {
		err := encoder.StartMetricID(123, 3)
		require.NoError(t, err)

		timestamp := time.Now().UnixMicro()
		value := 85.7

		err = encoder.AddDataPoint(timestamp, value, "")
		require.NoError(t, err)

		// Verify encoder state
		expectedTsLen := encoder.ts.length + 1
		expectedValLen := encoder.val.length + 1
		require.Equal(t, expectedTsLen, encoder.tsEncoder.Len())
		require.Equal(t, expectedValLen, encoder.valEncoder.Len())
	})

	t.Run("TooManyDataPoints", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.StartMetricID(456, 2)
		require.NoError(t, err)

		// Add allowed number of data points
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 2.0, "")
		require.NoError(t, err)

		// This should fail
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 3.0, "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "too many data points")
	})
}

func TestNumericEncoder_AddDataPoints(t *testing.T) {
	encoder := createTestEncoder(t)

	t.Run("EmptySlices", func(t *testing.T) {
		err := encoder.StartMetricID(123, 5)
		require.NoError(t, err)

		err = encoder.AddDataPoints([]int64{}, []float64{}, nil)
		require.NoError(t, err) // Should be no-op
	})

	t.Run("MismatchedLengths", func(t *testing.T) {
		e := createTestEncoder(t)
		err := e.StartMetricID(123, 5)
		require.NoError(t, err)

		timestamps := []int64{1, 2, 3}
		values := []float64{1.0, 2.0} // One less value

		err = e.AddDataPoints(timestamps, values, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "mismatched lengths")
	})

	t.Run("ValidDataPoints", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.StartMetricID(456, 3)
		require.NoError(t, err)

		now := time.Now().UnixMicro()
		timestamps := []int64{now, now + 1000000, now + 2000000}
		values := []float64{10.5, 20.3, 30.7}

		err = encoder.AddDataPoints(timestamps, values, nil)
		require.NoError(t, err)

		// Verify all data was added
		expectedTsLen := encoder.ts.length + 3
		expectedValLen := encoder.val.length + 3
		require.Equal(t, expectedTsLen, encoder.tsEncoder.Len())
		require.Equal(t, expectedValLen, encoder.valEncoder.Len())
	})

	t.Run("TooManyDataPoints", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.StartMetricID(789, 2)
		require.NoError(t, err)

		timestamps := []int64{1, 2, 3, 4} // More than claimed (2)
		values := []float64{1.0, 2.0, 3.0, 4.0}

		err = encoder.AddDataPoints(timestamps, values, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "too many data points")
	})
}

func TestNumericEncoder_MixedPointAPIsPreserveOrder(t *testing.T) {
	tsEncodings := []format.EncodingType{format.TypeRaw, format.TypeDelta, format.TypeDeltaPacked}
	valEncodings := []format.EncodingType{format.TypeRaw, format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE}
	pointCounts := []int{1, 10, 50, 63, 64, 65, 100, 200, 512, 513}
	endians := []struct {
		name string
		big  bool
	}{
		{name: "little", big: false},
		{name: "big", big: true},
	}

	for _, tsEnc := range tsEncodings {
		for _, valEnc := range valEncodings {
			for _, hasTag := range []bool{false, true} {
				for _, endianCase := range endians {
					for _, points := range pointCounts {
						name := fmt.Sprintf("ts=%v/val=%v/tags=%t/endian=%s/n=%d", tsEnc, valEnc, hasTag, endianCase.name, points)
						t.Run(name, func(t *testing.T) {
							want := encodePointAPIFixture(t, tsEnc, valEnc, hasTag, points, false, endianCase.big)
							got := encodePointAPIFixture(t, tsEnc, valEnc, hasTag, points, true, endianCase.big)
							require.Equal(t, want, got)
						})
					}
				}
			}
		}
	}
}

// TestNumericEncoder_MixedPointAPIsLargeBatch pins that a few AddDataPoint
// calls followed by an AddDataPoints batch large enough for the vectorized
// timestamp paths encode the same bytes as a single AddDataPoints call.
func TestNumericEncoder_MixedPointAPIsLargeBatch(t *testing.T) {
	tsEncodings := []format.EncodingType{format.TypeRaw, format.TypeDelta, format.TypeDeltaPacked}
	singles := []int{1, 3, 5, 6}
	pointCounts := []int{40, 75, 300}

	for _, tsEnc := range tsEncodings {
		for _, head := range singles {
			for _, points := range pointCounts {
				t.Run(fmt.Sprintf("ts=%v/head=%d/n=%d", tsEnc, head, points), func(t *testing.T) {
					timestamps := make([]int64, points)
					values := make([]float64, points)
					for i := range points {
						timestamps[i] = 1_700_000_000_000_000 + int64(i)*1_000_000 + int64((i*31)%997)
						values[i] = float64(i*17) / 100
					}

					encode := func(head int) []byte {
						enc, err := NewNumericEncoder(time.Unix(1_700_000_000, 0).UTC(),
							WithTimestampEncoding(tsEnc), WithValueEncoding(format.TypeGorilla))
						require.NoError(t, err)
						require.NoError(t, enc.StartMetricID(1, points))
						for i := range head {
							require.NoError(t, enc.AddDataPoint(timestamps[i], values[i], ""))
						}
						require.NoError(t, enc.AddDataPoints(timestamps[head:], values[head:], nil))
						require.NoError(t, enc.EndMetric())
						data, err := enc.Finish()
						require.NoError(t, err)

						return data
					}

					want := encode(0)
					got := encode(head)
					require.Equal(t, want, got)

					decoder, err := NewNumericDecoder(got)
					require.NoError(t, err)
					blob, err := decoder.Decode()
					require.NoError(t, err)
					decoded := make([]int64, 0, points)
					for ts := range blob.AllTimestamps(1) {
						decoded = append(decoded, ts)
					}
					require.Equal(t, timestamps, decoded)
				})
			}
		}
	}
}

func TestNumericEncoder_EndMetric(t *testing.T) {
	t.Run("NoMetricStarted", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.EndMetric()
		require.Error(t, err)
		require.Contains(t, err.Error(), "no metric started")
	})

	t.Run("NoDataPointsAdded", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.StartMetricID(123, 2)
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.Error(t, err)
		require.Contains(t, err.Error(), "no data points added")
	})

	t.Run("DataPointCountMismatch", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.StartMetricID(123, 3)
		require.NoError(t, err)

		// Add only 2 data points when 3 were claimed
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 2.0, "")
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.Error(t, err)
		require.Contains(t, err.Error(), "data point count mismatch")
	})

	t.Run("ValidEndMetric", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.StartMetricID(456, 2)
		require.NoError(t, err)

		// Add exact number of claimed data points
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 10.5, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro()+1000000, 20.3, "")
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)

		// Verify state reset
		require.Equal(t, uint64(0), encoder.curMetricID)
		require.Equal(t, 0, encoder.claimed)
		require.Len(t, encoder.indexEntries, 1)

		// Verify index entry
		entry := encoder.indexEntries[0]
		require.Equal(t, uint64(456), entry.MetricID)
		require.Equal(t, 2, entry.Count)
	})

	t.Run("MultipleMetrics", func(t *testing.T) {
		encoder := createTestEncoder(t)
		now := time.Now().UnixMicro()

		// First metric
		err := encoder.StartMetricID(100, 2)
		require.NoError(t, err)
		err = encoder.AddDataPoint(now, 1.0, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(now+1000000, 2.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Second metric
		err = encoder.StartMetricID(200, 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(now+2000000, 3.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Verify both metrics were recorded
		require.Len(t, encoder.indexEntries, 2)

		// Verify offset tracking (second metric should have non-zero offsets)
		entry1 := encoder.indexEntries[0]
		entry2 := encoder.indexEntries[1]

		require.Equal(t, uint64(100), entry1.MetricID)
		require.Equal(t, uint64(200), entry2.MetricID)

		// Second metric's offsets should be after first metric's data
		require.True(t, entry2.TimestampOffset > entry1.TimestampOffset)
		require.True(t, entry2.ValueOffset > entry1.ValueOffset)
	})
}

func TestNumericEncoder_Finish(t *testing.T) {
	t.Run("MetricNotEnded", func(t *testing.T) {
		encoder := createTestEncoder(t)
		err := encoder.StartMetricID(123, 1)
		require.NoError(t, err)

		_, err = encoder.Finish()
		require.Error(t, err)
		require.Contains(t, err.Error(), "unended metric")
	})

	t.Run("NoMetricsAdded", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Try to finish without adding any metrics
		_, err := encoder.Finish()
		require.Error(t, err)
		require.ErrorIs(t, err, errs.ErrNoMetricsAdded)
	})

	t.Run("ValidFinish", func(t *testing.T) {
		encoder := createTestEncoder(t)
		now := time.Now().UnixMicro()

		// Add first metric
		err := encoder.StartMetricID(100, 2)
		require.NoError(t, err)
		err = encoder.AddDataPoints([]int64{now, now + 1000000}, []float64{1.0, 2.0}, nil)
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Add second metric
		err = encoder.StartMetricID(200, 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(now+2000000, 3.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Finish encoding
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)
		require.Greater(t, len(blob), 0)

		// Verify blob contains expected sections
		// At minimum: header (32 bytes) + 2 index entries (32 bytes) + compressed data
		minExpectedSize := 32 + 2*16 // header + index entries
		require.GreaterOrEqual(t, len(blob), minExpectedSize)
	})

	t.Run("EmptyEncoder", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Finish without adding any metrics should now return error
		blob, err := encoder.Finish()
		require.Error(t, err)
		require.ErrorIs(t, err, errs.ErrNoMetricsAdded)
		require.Nil(t, blob)
	})
}

func TestNumericEncoder_FinishInto(t *testing.T) {
	// encodeFixture adds two metrics with fixed data and a fixed start time so
	// two encoders produce byte-identical blobs.
	encodeFixture := func(t *testing.T) *NumericEncoder {
		t.Helper()
		encoder, err := NewNumericEncoder(time.Unix(1700000000, 0).UTC())
		require.NoError(t, err)
		base := int64(1700000000000000)

		require.NoError(t, encoder.StartMetricID(100, 2))
		require.NoError(t, encoder.AddDataPoints([]int64{base, base + 1000000}, []float64{1.5, 2.5}, nil))
		require.NoError(t, encoder.EndMetric())

		require.NoError(t, encoder.StartMetricID(200, 1))
		require.NoError(t, encoder.AddDataPoint(base+2000000, 3.5, ""))
		require.NoError(t, encoder.EndMetric())

		return encoder
	}

	t.Run("NilDstEqualsFinish", func(t *testing.T) {
		want, err := encodeFixture(t).Finish()
		require.NoError(t, err)

		got, err := encodeFixture(t).FinishInto(nil)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})

	t.Run("PreservesPrefix", func(t *testing.T) {
		want, err := encodeFixture(t).Finish()
		require.NoError(t, err)

		prefix := []byte("prefix-bytes")
		got, err := encodeFixture(t).FinishInto(append([]byte(nil), prefix...))
		require.NoError(t, err)
		require.Equal(t, prefix, got[:len(prefix)])
		require.Equal(t, want, got[len(prefix):])
	})

	t.Run("ReusesCapacity", func(t *testing.T) {
		want, err := encodeFixture(t).Finish()
		require.NoError(t, err)

		dst := make([]byte, 0, len(want)+1024)
		got, err := encodeFixture(t).FinishInto(dst)
		require.NoError(t, err)
		require.Equal(t, want, got)
		// No reallocation: the result shares dst's backing array.
		require.Same(t, &dst[:1][0], &got[0])

		// The blob round-trips through the decoder.
		decoder, err := NewNumericDecoder(got)
		require.NoError(t, err)
		decoded, err := decoder.Decode()
		require.NoError(t, err)
		require.Equal(t, 2, decoded.MetricCount())
	})

	t.Run("ErrorReturnsDstUnchanged", func(t *testing.T) {
		encoder := createTestEncoder(t)
		dst := []byte("existing")
		got, err := encoder.FinishInto(dst)
		require.Error(t, err)
		require.ErrorIs(t, err, errs.ErrNoMetricsAdded)
		require.Equal(t, []byte("existing"), got)
	})
}

func TestNumericEncoder_ValidationMethods(t *testing.T) {
	encoder := createTestEncoder(t)

	t.Run("validateMetricData", func(t *testing.T) {
		// Set up a proper encoder with a started metric for 3 data points
		err := encoder.StartMetricID(123, 3)
		require.NoError(t, err)

		// Valid data - matching counts and matches claimed count
		err = encoder.validateMetricData(3, 3, 3)
		require.NoError(t, err)

		// Test with a fresh encoder for other error cases
		encoder2 := createTestEncoder(t)
		err = encoder2.StartMetricID(456, 2) // Claim 2 data points
		require.NoError(t, err)

		// No timestamps
		err = encoder2.validateMetricData(0, 3, 3)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no data points added")

		// No values
		err = encoder2.validateMetricData(3, 0, 3)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no data points added")

		// Count mismatch
		err = encoder2.validateMetricData(3, 2, 3)
		require.Error(t, err)
		require.Contains(t, err.Error(), "data point count mismatch")

		// Data points count mismatch with claimed
		err = encoder2.validateMetricData(1, 1, 2) // Only 1 but claimed 2
		require.Error(t, err)
		require.Contains(t, err.Error(), "data point count mismatch")
	})
}

func TestNumericEncoder_ConfigurationMethods(t *testing.T) {
	encoder := createTestEncoder(t)

	t.Run("setTimestampEncoding", func(t *testing.T) {
		err := encoder.setTimestampEncoding(format.TypeRaw)
		require.NoError(t, err)

		err = encoder.setTimestampEncoding(format.TypeDelta)
		require.NoError(t, err)

		err = encoder.setTimestampEncoding(format.TypeDeltaPacked)
		require.NoError(t, err)

		err = encoder.setTimestampEncoding(format.TypeGorilla)
		require.Error(t, err)
		require.Contains(t, err.Error(), "encoding is not supported for timestamps")

		err = encoder.setTimestampEncoding(format.TypeChimp)
		require.Error(t, err)
		require.Contains(t, err.Error(), "encoding is not supported for timestamps")

		err = encoder.setTimestampEncoding(format.EncodingType(99))
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid timestamp encoding")
	})

	t.Run("setValueEncoding", func(t *testing.T) {
		err := encoder.setValueEncoding(format.TypeRaw)
		require.NoError(t, err)

		err = encoder.setValueEncoding(format.TypeGorilla)
		require.NoError(t, err)

		for _, enc := range []format.EncodingType{format.TypeDelta, format.TypeDeltaPacked} {
			err = encoder.setValueEncoding(enc)
			require.Error(t, err)
			require.Contains(t, err.Error(), "encoding is not supported for values")
		}

		err = encoder.setValueEncoding(format.EncodingType(99))
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid value encoding")
	})

	t.Run("setTimestampCompression", func(t *testing.T) {
		for _, compression := range []format.CompressionType{
			format.CompressionNone,
			format.CompressionZstd,
			format.CompressionS2,
			format.CompressionLZ4,
		} {
			err := encoder.setTimestampCompression(compression)
			require.NoError(t, err)
		}
	})

	t.Run("setValueCompression", func(t *testing.T) {
		err := encoder.setValueCompression(format.CompressionNone)
		require.NoError(t, err)

		err = encoder.setValueCompression(format.CompressionZstd)
		require.NoError(t, err)
	})

	t.Run("setEndianess", func(t *testing.T) {
		// These should not return errors
		encoder.setEndianess(littleEndianOpt)
		encoder.setEndianess(bigEndianOpt)
		encoder.setEndianess(endianness(99)) // Should default to little endian
	})
}

func TestNumericEncoder_Integration(t *testing.T) {
	t.Run("CompleteWorkflow", func(t *testing.T) {
		encoder, err := NewNumericEncoder(time.Now())
		require.NoError(t, err)

		now := time.Now().UnixMicro()

		// Metric 1: CPU usage with 3 data points
		err = encoder.StartMetricName("cpu.usage", 3)
		require.NoError(t, err)

		err = encoder.AddDataPoint(now, 85.5, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(now+1000000, 90.2, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(now+2000000, 87.8, "")
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)

		// Metric 2: Memory usage with bulk data points
		err = encoder.StartMetricName("memory.usage", 2)
		require.NoError(t, err)

		timestamps := []int64{now + 3000000, now + 4000000}
		values := []float64{75.3, 78.1}
		err = encoder.AddDataPoints(timestamps, values, nil)
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)

		// Finish and get blob
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)
		require.Greater(t, len(blob), 64) // Should be substantial size

		// Verify blob structure (basic checks)
		// First 32 bytes should be header
		require.GreaterOrEqual(t, len(blob), 32)
	})
}

// ==============================================================================
// NumericBlobSet Tests
// ==============================================================================

// ==============================================================================
// Offset Delta Encoding Tests
// ==============================================================================

func TestNumericEncoder_TimestampOffsetDelta(t *testing.T) {
	startTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	encoder, err := NewNumericEncoder(startTime, WithTimestampEncoding(format.TypeRaw), WithValueEncoding(format.TypeRaw))
	require.NoError(t, err)

	// Metric 1: 5 data points (timestamps: 40 bytes, values: 40 bytes with raw encoding)
	metric1Name := "cpu.usage"
	metric1ID := hash.ID(metric1Name)
	require.NoError(t, encoder.StartMetricID(metric1ID, 5))

	ts1 := startTime.UnixMicro()
	for i := range 5 {
		require.NoError(t, encoder.AddDataPoint(ts1+int64(i)*1000000, float64(i)*1.5, ""))
	}
	require.NoError(t, encoder.EndMetric())

	// Metric 2: 3 data points (timestamps: 24 bytes, values: 24 bytes)
	metric2Name := "memory.usage"
	metric2ID := hash.ID(metric2Name)
	require.NoError(t, encoder.StartMetricID(metric2ID, 3))

	ts2 := ts1 + 10000000
	for i := range 3 {
		require.NoError(t, encoder.AddDataPoint(ts2+int64(i)*1000000, float64(i)*2.0, ""))
	}
	require.NoError(t, encoder.EndMetric())

	// Metric 3: 7 data points (timestamps: 56 bytes, values: 56 bytes)
	metric3Name := "disk.usage"
	metric3ID := hash.ID(metric3Name)
	require.NoError(t, encoder.StartMetricID(metric3ID, 7))

	ts3 := ts2 + 20000000
	for i := range 7 {
		require.NoError(t, encoder.AddDataPoint(ts3+int64(i)*1000000, float64(i)*3.0, ""))
	}
	require.NoError(t, encoder.EndMetric())

	// Get encoded data
	data, err := encoder.Finish()
	require.NoError(t, err)

	// Verify index entries have delta offsets stored
	entries := encoder.indexEntries
	require.Len(t, entries, 3)

	// First metric: offset delta should equal absolute offset (since lastTsOffset and lastValOffset were 0)
	// With raw encoding, each timestamp is 8 bytes and each value is 8 bytes
	entry1 := entries[0]
	require.Equal(t, metric1ID, entry1.MetricID)
	require.Equal(t, 5, entry1.Count)
	expectedTsOffset1 := 0 // First metric starts at 0
	expectedValOffset1 := 0
	require.Equal(t, expectedTsOffset1, entry1.TimestampOffset, "First metric TimestampOffset should be 0 (delta from 0)")
	require.Equal(t, expectedValOffset1, entry1.ValueOffset, "First metric ValueOffset should be 0 (delta from 0)")

	// Second metric: offset delta should be the size of metric1's timestamps/values
	entry2 := entries[1]
	require.Equal(t, metric2ID, entry2.MetricID)
	require.Equal(t, 3, entry2.Count)
	expectedTsDelta2 := 5 * 8  // 5 timestamps × 8 bytes each = 40 bytes
	expectedValDelta2 := 5 * 8 // 5 values × 8 bytes each = 40 bytes
	require.Equal(t, expectedTsDelta2, entry2.TimestampOffset, "Second metric TimestampOffset should be delta of 40 bytes")
	require.Equal(t, expectedValDelta2, entry2.ValueOffset, "Second metric ValueOffset should be delta of 40 bytes")

	// Third metric: offset delta should be the size of metric2's timestamps/values
	entry3 := entries[2]
	require.Equal(t, metric3ID, entry3.MetricID)
	require.Equal(t, 7, entry3.Count)
	expectedTsDelta3 := 3 * 8  // 3 timestamps × 8 bytes each = 24 bytes
	expectedValDelta3 := 3 * 8 // 3 values × 8 bytes each = 24 bytes
	require.Equal(t, expectedTsDelta3, entry3.TimestampOffset, "Third metric TimestampOffset should be delta of 24 bytes")
	require.Equal(t, expectedValDelta3, entry3.ValueOffset, "Third metric ValueOffset should be delta of 24 bytes")

	// Now decode and verify absolute offsets are reconstructed correctly
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	// Verify decoded entries have absolute offsets for both timestamps and values
	decodedEntry1, ok := blob.index.GetByID(metric1ID)
	require.True(t, ok)
	require.Equal(t, 0, decodedEntry1.TimestampOffset, "Decoded metric1 should have absolute TimestampOffset 0")
	require.Equal(t, 0, decodedEntry1.ValueOffset, "Decoded metric1 should have absolute ValueOffset 0")

	decodedEntry2, ok := blob.index.GetByID(metric2ID)
	require.True(t, ok)
	require.Equal(t, 40, decodedEntry2.TimestampOffset, "Decoded metric2 should have absolute TimestampOffset 40")
	require.Equal(t, 40, decodedEntry2.ValueOffset, "Decoded metric2 should have absolute ValueOffset 40")

	decodedEntry3, ok := blob.index.GetByID(metric3ID)
	require.True(t, ok)
	require.Equal(t, 64, decodedEntry3.TimestampOffset, "Decoded metric3 should have absolute TimestampOffset 64 (40+24)")
	require.Equal(t, 64, decodedEntry3.ValueOffset, "Decoded metric3 should have absolute ValueOffset 64 (40+24)")

	// Verify we can correctly read timestamps using reconstructed offsets
	timestamps1 := make([]int64, 0, 5)
	for ts := range blob.AllTimestamps(metric1ID) {
		timestamps1 = append(timestamps1, ts)
	}
	require.Len(t, timestamps1, 5)
	require.Equal(t, ts1, timestamps1[0])

	timestamps2 := make([]int64, 0, 3)
	for ts := range blob.AllTimestamps(metric2ID) {
		timestamps2 = append(timestamps2, ts)
	}
	require.Len(t, timestamps2, 3)
	require.Equal(t, ts2, timestamps2[0])

	timestamps3 := make([]int64, 0, 7)
	for ts := range blob.AllTimestamps(metric3ID) {
		timestamps3 = append(timestamps3, ts)
	}
	require.Len(t, timestamps3, 7)
	require.Equal(t, ts3, timestamps3[0])
}

func TestNumericEncoder_TimestampOffsetDelta_SingleMetric(t *testing.T) {
	startTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	encoder, err := NewNumericEncoder(startTime)
	require.NoError(t, err)

	metricID := hash.ID("single.metric")
	require.NoError(t, encoder.StartMetricID(metricID, 10))

	ts := startTime.UnixMicro()
	for i := range 10 {
		require.NoError(t, encoder.AddDataPoint(ts+int64(i)*1000000, float64(i), ""))
	}
	require.NoError(t, encoder.EndMetric())

	data, err := encoder.Finish()
	require.NoError(t, err)

	// First metric should have both offset deltas of 0 (starts at beginning)
	entries := encoder.indexEntries
	require.Len(t, entries, 1)
	require.Equal(t, 0, entries[0].TimestampOffset)
	require.Equal(t, 0, entries[0].ValueOffset)

	// Decode and verify
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	decodedEntry, ok := blob.index.GetByID(metricID)
	require.True(t, ok)
	require.Equal(t, 0, decodedEntry.TimestampOffset)
	require.Equal(t, 0, decodedEntry.ValueOffset)

	timestamps := make([]int64, 0, 10)
	for ts := range blob.AllTimestamps(metricID) {
		timestamps = append(timestamps, ts)
	}
	require.Len(t, timestamps, 10)
	require.Equal(t, ts, timestamps[0])
}

func TestNumericEncoder_TimestampOffsetDelta_VaryingDataPoints(t *testing.T) {
	startTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	metricCount := 5

	encoder, err := NewNumericEncoder(startTime, WithTimestampEncoding(format.TypeRaw), WithValueEncoding(format.TypeRaw))
	require.NoError(t, err)

	metricSizes := []int{1, 10, 3, 20, 5}
	metricIDs := make([]uint64, metricCount)
	expectedAbsoluteTsOffsets := make([]int, metricCount)
	expectedAbsoluteValOffsets := make([]int, metricCount)

	currentAbsoluteTsOffset := 0
	currentAbsoluteValOffset := 0
	baseTS := startTime.UnixMicro()

	for i, size := range metricSizes {
		metricName := "metric" + string(rune('A'+i))
		metricIDs[i] = hash.ID(metricName)
		expectedAbsoluteTsOffsets[i] = currentAbsoluteTsOffset
		expectedAbsoluteValOffsets[i] = currentAbsoluteValOffset

		require.NoError(t, encoder.StartMetricID(metricIDs[i], size))

		ts := baseTS + int64(i)*10000000
		for j := range size {
			require.NoError(t, encoder.AddDataPoint(ts+int64(j)*1000000, float64(j), ""))
		}
		require.NoError(t, encoder.EndMetric())

		// Calculate next absolute offsets (raw encoding: 8 bytes per timestamp and value)
		currentAbsoluteTsOffset += size * 8
		currentAbsoluteValOffset += size * 8
	}

	data, err := encoder.Finish()
	require.NoError(t, err)

	// Verify encoder stored delta offsets
	entries := encoder.indexEntries
	require.Len(t, entries, metricCount)

	// First entry should have deltas = 0
	require.Equal(t, 0, entries[0].TimestampOffset)
	require.Equal(t, 0, entries[0].ValueOffset)

	// Subsequent entries should have deltas equal to previous metric's size
	for i := 1; i < metricCount; i++ {
		expectedDelta := metricSizes[i-1] * 8
		require.Equal(t, expectedDelta, entries[i].TimestampOffset,
			"Metric %d TimestampOffset should have delta = %d bytes (previous metric had %d timestamps)",
			i, expectedDelta, metricSizes[i-1])
		require.Equal(t, expectedDelta, entries[i].ValueOffset,
			"Metric %d ValueOffset should have delta = %d bytes (previous metric had %d values)",
			i, expectedDelta, metricSizes[i-1])
	}

	// Decode and verify absolute offsets are reconstructed
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	for i, metricID := range metricIDs {
		decodedEntry, ok := blob.index.GetByID(metricID)
		require.True(t, ok, "Metric %d should exist in decoded blob", i)
		require.Equal(t, expectedAbsoluteTsOffsets[i], decodedEntry.TimestampOffset,
			"Decoded metric %d should have absolute TimestampOffset %d", i, expectedAbsoluteTsOffsets[i])
		require.Equal(t, expectedAbsoluteValOffsets[i], decodedEntry.ValueOffset,
			"Decoded metric %d should have absolute ValueOffset %d", i, expectedAbsoluteValOffsets[i])

		// Verify data can be read correctly
		var timestamps []int64
		for ts := range blob.AllTimestamps(metricID) {
			timestamps = append(timestamps, ts)
		}
		require.Len(t, timestamps, metricSizes[i], "Metric %d should have %d timestamps", i, metricSizes[i])
	}
}

func TestNumericEncoder_TimestampOffsetDelta_WithDeltaEncoding(t *testing.T) {
	startTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	metricCount := 3

	encoder, err := NewNumericEncoder(startTime, WithTimestampEncoding(format.TypeDelta))
	require.NoError(t, err)

	metricIDs := make([]uint64, metricCount)
	baseTS := startTime.UnixMicro()

	// Metric 1: 5 sequential timestamps (highly compressible)
	metricIDs[0] = hash.ID("metric1")
	require.NoError(t, encoder.StartMetricID(metricIDs[0], 5))
	for i := range 5 {
		require.NoError(t, encoder.AddDataPoint(baseTS+int64(i)*1000000, float64(i), ""))
	}
	require.NoError(t, encoder.EndMetric())

	// Metric 2: 3 timestamps
	metricIDs[1] = hash.ID("metric2")
	require.NoError(t, encoder.StartMetricID(metricIDs[1], 3))
	for i := range 3 {
		require.NoError(t, encoder.AddDataPoint(baseTS+int64(i)*2000000, float64(i), ""))
	}
	require.NoError(t, encoder.EndMetric())

	// Metric 3: 4 timestamps
	metricIDs[2] = hash.ID("metric3")
	require.NoError(t, encoder.StartMetricID(metricIDs[2], 4))
	for i := range 4 {
		require.NoError(t, encoder.AddDataPoint(baseTS+int64(i)*500000, float64(i), ""))
	}
	require.NoError(t, encoder.EndMetric())

	data, err := encoder.Finish()
	require.NoError(t, err)

	// With delta encoding, the sizes will be variable (not fixed 8 bytes per timestamp)
	// Verify encoder stored deltas
	entries := encoder.indexEntries
	require.Len(t, entries, 3)

	// First metric: delta = 0 (absolute offset at start)
	require.Equal(t, 0, entries[0].TimestampOffset)

	// Second and third metrics: deltas should be non-zero and different from raw encoding
	// We can't predict exact sizes with delta encoding, but we can verify logic consistency
	offset1 := entries[0].TimestampOffset
	delta2 := entries[1].TimestampOffset
	delta3 := entries[2].TimestampOffset

	require.Greater(t, delta2, 0, "Second metric should have non-zero delta")
	require.Greater(t, delta3, 0, "Third metric should have non-zero delta")

	// Decode and verify absolute offsets are reconstructed correctly
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	// Verify reconstructed absolute offsets
	decodedEntry1, ok := blob.index.GetByID(metricIDs[0])
	require.True(t, ok)
	require.Equal(t, offset1, decodedEntry1.TimestampOffset, "First metric absolute offset should be 0")

	decodedEntry2, ok := blob.index.GetByID(metricIDs[1])
	require.True(t, ok)
	expectedAbsOffset2 := offset1 + delta2
	require.Equal(t, expectedAbsOffset2, decodedEntry2.TimestampOffset,
		"Second metric absolute offset should be sum of deltas")

	decodedEntry3, ok := blob.index.GetByID(metricIDs[2])
	require.True(t, ok)
	expectedAbsOffset3 := expectedAbsOffset2 + delta3
	require.Equal(t, expectedAbsOffset3, decodedEntry3.TimestampOffset,
		"Third metric absolute offset should be sum of all deltas")

	// Verify data integrity - can read all timestamps correctly
	for i, metricID := range metricIDs {
		var timestamps []int64
		for ts := range blob.AllTimestamps(metricID) {
			timestamps = append(timestamps, ts)
		}
		require.NotEmpty(t, timestamps, "Metric %d should have timestamps", i)
	}
}

func TestNumericEncoder_TimestampOffsetDelta_RoundTrip(t *testing.T) {
	testCases := []struct {
		name        string
		metricCount int
		dataSizes   []int // number of data points per metric
	}{
		{
			name:        "Two metrics equal size",
			metricCount: 2,
			dataSizes:   []int{10, 10},
		},
		{
			name:        "Three metrics varying sizes",
			metricCount: 3,
			dataSizes:   []int{5, 15, 8},
		},
		{
			name:        "Five metrics mixed sizes",
			metricCount: 5,
			dataSizes:   []int{1, 20, 3, 10, 7},
		},
		{
			name:        "Ten metrics",
			metricCount: 10,
			dataSizes:   []int{2, 4, 6, 8, 10, 12, 14, 16, 18, 20},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			startTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
			encoder, err := NewNumericEncoder(startTime)
			require.NoError(t, err)

			metricIDs := make([]uint64, tc.metricCount)
			expectedData := make(map[uint64][]float64)

			baseTS := startTime.UnixMicro()
			for i := 0; i < tc.metricCount; i++ {
				metricName := "metric" + string(rune('0'+i))
				metricIDs[i] = hash.ID(metricName)

				require.NoError(t, encoder.StartMetricID(metricIDs[i], tc.dataSizes[i]))

				values := make([]float64, tc.dataSizes[i])
				ts := baseTS + int64(i)*10000000
				for j := 0; j < tc.dataSizes[i]; j++ {
					val := float64(i*100 + j)
					values[j] = val
					require.NoError(t, encoder.AddDataPoint(ts+int64(j)*1000000, val, ""))
				}
				expectedData[metricIDs[i]] = values

				require.NoError(t, encoder.EndMetric())
			}

			data, err := encoder.Finish()
			require.NoError(t, err)

			// Decode
			decoder, err := NewNumericDecoder(data)
			require.NoError(t, err)

			blob, err := decoder.Decode()
			require.NoError(t, err)

			// Verify all metrics can be read with correct data
			for i, metricID := range metricIDs {
				var timestamps []int64
				for ts := range blob.AllTimestamps(metricID) {
					timestamps = append(timestamps, ts)
				}
				require.Len(t, timestamps, tc.dataSizes[i],
					"Metric %d should have %d timestamps", i, tc.dataSizes[i])

				var values []float64
				for val := range blob.AllValues(metricID) {
					values = append(values, val)
				}
				require.Len(t, values, tc.dataSizes[i],
					"Metric %d should have %d values", i, tc.dataSizes[i])

				// Verify values match
				expectedValues := expectedData[metricID]
				for j, val := range values {
					require.Equal(t, expectedValues[j], val,
						"Metric %d value %d mismatch", i, j)
				}
			}
		})
	}
}

// TestNumericEncoderCollisionDetection tests that collision detection works correctly
func TestNumericEncoderCollisionDetection(t *testing.T) {
	encoder, err := NewNumericEncoder(time.Now())
	require.NoError(t, err)

	// Start first metric
	err = encoder.StartMetricName("test.metric", 1)
	require.NoError(t, err)
	err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
	require.NoError(t, err)
	err = encoder.EndMetric()
	require.NoError(t, err)

	// Try to start metric with same name (should fail with duplicate error)
	err = encoder.StartMetricName("test.metric", 1)
	require.Error(t, err)
	require.ErrorIs(t, err, errs.ErrMetricAlreadyStarted)

	// HasMetricNames should still be false (no real collision)
	require.False(t, encoder.header.Flag.HasMetricNames())
}

// TestNumericEncoderNoCollision tests normal encoding without collisions
func TestNumericEncoderNoCollision(t *testing.T) {
	encoder, err := NewNumericEncoder(time.Now())
	require.NoError(t, err)

	metrics := []string{"cpu.usage", "memory.total", "disk.io"}
	ts := time.Now().UnixMicro()

	for _, metricName := range metrics {
		err = encoder.StartMetricName(metricName, 2)
		require.NoError(t, err)

		err = encoder.AddDataPoint(ts, 100.0, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(ts+1000, 200.0, "")
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	// Should not have metric names payload (no collision)
	require.False(t, encoder.header.Flag.HasMetricNames())

	// Finish encoding
	data, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, data)

	// Decode and verify
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, 3, len(blob.index.byID))
}

// TestNumericEncoderWithMetricNamesPayload tests encoding with metric names payload
// This test simulates the case where metric names payload is explicitly enabled
func TestNumericEncoderWithMetricNamesPayload(t *testing.T) {
	encoder, err := NewNumericEncoder(time.Now())
	require.NoError(t, err)

	// Manually enable metric names payload (simulating collision detection)
	encoder.header.Flag.SetHasMetricNames(true)

	metrics := []string{"test.metric.one", "test.metric.two"}
	ts := time.Now().UnixMicro()

	for _, metricName := range metrics {
		err = encoder.StartMetricName(metricName, 1)
		require.NoError(t, err)

		err = encoder.AddDataPoint(ts, 42.0, "")
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	// Should have metric names payload
	require.True(t, encoder.header.Flag.HasMetricNames())

	// Finish encoding
	data, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, data)

	// Decode and verify
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, 2, len(blob.index.byID))

	// Header should indicate metric names present
	require.True(t, blob.HasMetricNames())
}

// TestNumericEncoderDecoderRoundTrip tests full encode/decode cycle
func TestNumericEncoderDecoderRoundTrip(t *testing.T) {
	tests := []struct {
		name                string
		metrics             []string
		dataPointsPerMetric int
		enableMetricNames   bool
	}{
		{
			name:                "small blob without metric names",
			metrics:             []string{"m1", "m2", "m3"},
			dataPointsPerMetric: 5,
			enableMetricNames:   false,
		},
		{
			name:                "small blob with metric names",
			metrics:             []string{"m1", "m2", "m3"},
			dataPointsPerMetric: 5,
			enableMetricNames:   true,
		},
		{
			name:                "large blob without metric names",
			metrics:             generateMetricNames(100),
			dataPointsPerMetric: 10,
			enableMetricNames:   false,
		},
		{
			name:                "large blob with metric names",
			metrics:             generateMetricNames(100),
			dataPointsPerMetric: 10,
			enableMetricNames:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoder, err := NewNumericEncoder(time.Now())
			require.NoError(t, err)

			if tt.enableMetricNames {
				encoder.header.Flag.SetHasMetricNames(true)
			}

			baseTs := time.Now().UnixMicro()

			// Encode all metrics
			for _, metricName := range tt.metrics {
				err = encoder.StartMetricName(metricName, tt.dataPointsPerMetric)
				require.NoError(t, err)

				for i := range tt.dataPointsPerMetric {
					ts := baseTs + int64(i*1000)
					value := float64(i) * 10.0
					err = encoder.AddDataPoint(ts, value, "")
					require.NoError(t, err)
				}

				err = encoder.EndMetric()
				require.NoError(t, err)
			}

			// Finish encoding
			data, err := encoder.Finish()
			require.NoError(t, err)
			require.NotEmpty(t, data)

			// Decode
			decoder, err := NewNumericDecoder(data)
			require.NoError(t, err)

			blob, err := decoder.Decode()
			require.NoError(t, err)
			require.Equal(t, len(tt.metrics), len(blob.index.byID))

			// Verify flag
			require.Equal(t, tt.enableMetricNames, blob.HasMetricNames())
		})
	}
}

// TestNumericEncoderMetricNamesOrdering tests that metric names maintain order
func TestNumericEncoderMetricNamesOrdering(t *testing.T) {
	encoder, err := NewNumericEncoder(time.Now())
	require.NoError(t, err)

	encoder.header.Flag.SetHasMetricNames(true)

	// Add metrics in specific order
	orderedMetrics := []string{
		"zzz.last",
		"aaa.first",
		"mmm.middle",
		"xyz.random",
		"abc.sorted",
	}

	ts := time.Now().UnixMicro()
	for _, metricName := range orderedMetrics {
		err = encoder.StartMetricName(metricName, 1)
		require.NoError(t, err)

		err = encoder.AddDataPoint(ts, 1.0, "")
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	// Verify metricNamesList maintains insertion order
	require.Equal(t, orderedMetrics, encoder.collisionTracker.GetMetricNames())

	// Encode and decode
	data, err := encoder.Finish()
	require.NoError(t, err)

	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, len(orderedMetrics), len(blob.index.byID))
}

// TestNumericEncoderEmptyMetricName tests that empty metric names are rejected
func TestNumericEncoderEmptyMetricName(t *testing.T) {
	encoder, err := NewNumericEncoder(time.Now())
	require.NoError(t, err)

	err = encoder.StartMetricName("", 1)
	require.Error(t, err)
	require.ErrorIs(t, err, errs.ErrInvalidMetricName)
}

// Helper function to generate metric names
func generateMetricNames(count int) []string {
	names := make([]string, count)
	for i := range count {
		// Generate unique names using index to avoid duplicates
		names[i] = "metric." + string(rune('a'+i%26)) + "." + string(rune('0'+i/26))
	}

	return names
}

// TestNumericEncoder_HeaderImmutability verifies that the original header
// remains unchanged after Finish() is called. This ensures the encoder is
// prepared for future stateless patterns where encoders can be reused.
func TestNumericEncoder_HeaderImmutability(t *testing.T) {
	t.Run("HeaderUnchangedAfterFinish", func(t *testing.T) {
		startTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		encoder, err := NewNumericEncoder(startTime)
		require.NoError(t, err)

		// Capture original header state before encoding
		originalMetricCount := encoder.header.MetricCount
		originalIndexOffset := encoder.header.IndexOffset
		originalTsOffset := encoder.header.TimestampPayloadOffset
		originalValOffset := encoder.header.ValuePayloadOffset
		originalTagOffset := encoder.header.TagPayloadOffset
		originalHasMetricNames := encoder.header.Flag.HasMetricNames()

		// Add some metrics
		err = encoder.StartMetricID(123, 2)
		require.NoError(t, err)
		err = encoder.AddDataPoint(1000, 1.0, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(2000, 2.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Call Finish - this should clone header, not mutate original
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)

		// Verify original header fields remain unchanged
		require.Equal(t, originalMetricCount, encoder.header.MetricCount,
			"original header MetricCount should not be mutated")
		require.Equal(t, originalIndexOffset, encoder.header.IndexOffset,
			"original header IndexOffset should not be mutated")
		require.Equal(t, originalTsOffset, encoder.header.TimestampPayloadOffset,
			"original header TimestampPayloadOffset should not be mutated")
		require.Equal(t, originalValOffset, encoder.header.ValuePayloadOffset,
			"original header ValuePayloadOffset should not be mutated")
		require.Equal(t, originalTagOffset, encoder.header.TagPayloadOffset,
			"original header TagPayloadOffset should not be mutated")
		require.Equal(t, originalHasMetricNames, encoder.header.Flag.HasMetricNames(),
			"original header HasMetricNames flag should not be mutated")
	})

	t.Run("CollisionFlagNotMutatingOriginalHeader", func(t *testing.T) {
		startTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		encoder, err := NewNumericEncoder(startTime)
		require.NoError(t, err)

		// Capture original flag state
		originalHasMetricNames := encoder.header.Flag.HasMetricNames()
		require.False(t, originalHasMetricNames, "should start with HasMetricNames=false")

		// Add metrics that will cause collision
		// These two strings have different hashes, but we'll use StartMetricName
		// to trigger collision detection logic
		err = encoder.StartMetricName("metric.test.1", 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(1000, 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Verify hasCollision flag might be set internally, but header unchanged
		require.Equal(t, originalHasMetricNames, encoder.header.Flag.HasMetricNames(),
			"original header HasMetricNames should not be mutated during StartMetricName")

		// After Finish, verify original header still unchanged
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)

		require.Equal(t, originalHasMetricNames, encoder.header.Flag.HasMetricNames(),
			"original header HasMetricNames should remain unchanged after Finish")
	})

	t.Run("MultipleMetricsHeaderImmutability", func(t *testing.T) {
		startTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		encoder, err := NewNumericEncoder(startTime)
		require.NoError(t, err)

		// Capture all original header values
		originalHeader := &struct {
			MetricCount            uint32
			IndexOffset            uint32
			TimestampPayloadOffset uint32
			ValuePayloadOffset     uint32
			TagPayloadOffset       uint32
			HasMetricNames         bool
		}{
			MetricCount:            encoder.header.MetricCount,
			IndexOffset:            encoder.header.IndexOffset,
			TimestampPayloadOffset: encoder.header.TimestampPayloadOffset,
			ValuePayloadOffset:     encoder.header.ValuePayloadOffset,
			TagPayloadOffset:       encoder.header.TagPayloadOffset,
			HasMetricNames:         encoder.header.Flag.HasMetricNames(),
		}

		// Add multiple metrics
		for i := uint64(100); i < 105; i++ {
			err = encoder.StartMetricID(i, 3)
			require.NoError(t, err)
			for j := range int64(3) {
				err = encoder.AddDataPoint(j*1000, float64(j), "")
				require.NoError(t, err)
			}
			err = encoder.EndMetric()
			require.NoError(t, err)
		}

		// Finish encoding
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)

		// Verify ALL original header fields remain unchanged
		require.Equal(t, originalHeader.MetricCount, encoder.header.MetricCount)
		require.Equal(t, originalHeader.IndexOffset, encoder.header.IndexOffset)
		require.Equal(t, originalHeader.TimestampPayloadOffset, encoder.header.TimestampPayloadOffset)
		require.Equal(t, originalHeader.ValuePayloadOffset, encoder.header.ValuePayloadOffset)
		require.Equal(t, originalHeader.TagPayloadOffset, encoder.header.TagPayloadOffset)
		require.Equal(t, originalHeader.HasMetricNames, encoder.header.Flag.HasMetricNames())
	})
}

// TestNumericEncoder_ExclusiveIdentifierMode tests that StartMetricID and StartMetricName
// cannot be mixed in the same encoder instance.
func TestNumericEncoder_ExclusiveIdentifierMode(t *testing.T) {
	t.Run("IDModeToNameModeFails", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Start with ID mode
		err := encoder.StartMetricID(123, 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Try to switch to name mode - should fail
		err = encoder.StartMetricName("metric.name", 1)
		require.Error(t, err)
		require.ErrorIs(t, err, errs.ErrMixedIdentifierMode)
		require.Contains(t, err.Error(), "cannot use StartMetricName after StartMetricID")
	})

	t.Run("NameModeToIDModeFails", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Start with name mode
		err := encoder.StartMetricName("metric.one", 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Try to switch to ID mode - should fail
		err = encoder.StartMetricID(456, 1)
		require.Error(t, err)
		require.ErrorIs(t, err, errs.ErrMixedIdentifierMode)
		require.Contains(t, err.Error(), "cannot use StartMetricID after StartMetricName")
	})

	t.Run("IDModeConsistentAllowed", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Multiple ID mode calls should work
		err := encoder.StartMetricID(123, 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		err = encoder.StartMetricID(456, 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 2.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		err = encoder.StartMetricID(789, 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 3.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)
	})

	t.Run("NameModeConsistentAllowed", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Multiple name mode calls should work
		err := encoder.StartMetricName("metric.one", 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		err = encoder.StartMetricName("metric.two", 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 2.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		err = encoder.StartMetricName("metric.three", 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 3.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)
	})

	t.Run("ModeIsSetCorrectly", func(t *testing.T) {
		encoder1 := createTestEncoder(t)
		encoder2 := createTestEncoder(t)

		// Initially undefined
		require.Equal(t, modeUndefined, encoder1.identifierMode)
		require.Equal(t, modeUndefined, encoder2.identifierMode)

		// After StartMetricID
		err := encoder1.StartMetricID(123, 1)
		require.NoError(t, err)
		require.Equal(t, modeUserID, encoder1.identifierMode)

		// After StartMetricName
		err = encoder2.StartMetricName("metric.name", 1)
		require.NoError(t, err)
		require.Equal(t, modeNameManaged, encoder2.identifierMode)
	})
}

// TestNumericEncoder_IDModeOptimization tests that ID mode doesn't create collision tracker
// and uses simple map for duplicate detection.
func TestNumericEncoder_IDModeOptimization(t *testing.T) {
	t.Run("IDModeNoCollisionTracker", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Start with ID mode
		err := encoder.StartMetricID(123, 1)
		require.NoError(t, err)

		// Verify collision tracker is NOT created
		require.Nil(t, encoder.collisionTracker, "ID mode should not create collision tracker")

		// Verify usedIDs is created
		require.NotNil(t, encoder.usedIDs, "ID mode should create usedIDs map")

		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Verify ID was tracked in usedIDs
		_, exists := encoder.usedIDs[123]
		require.True(t, exists, "Metric ID should be tracked in usedIDs")
	})

	t.Run("IDModeDuplicateDetection", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Add first metric
		err := encoder.StartMetricID(123, 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Try to add duplicate ID - should fail
		err = encoder.StartMetricID(123, 1)
		require.Error(t, err)
		require.ErrorIs(t, err, errs.ErrHashCollision)
		require.Contains(t, err.Error(), "metric ID 0x000000000000007b already used")
	})

	t.Run("IDModeMultipleMetrics", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Add multiple metrics
		for i := range 5 {
			err := encoder.StartMetricID(uint64(100+i), 2)
			require.NoError(t, err)
			err = encoder.AddDataPoint(time.Now().UnixMicro(), float64(i), "")
			require.NoError(t, err)
			err = encoder.AddDataPoint(time.Now().UnixMicro(), float64(i+1), "")
			require.NoError(t, err)
			err = encoder.EndMetric()
			require.NoError(t, err)
		}

		// Verify all IDs tracked
		require.Len(t, encoder.usedIDs, 5, "Should track all 5 metric IDs")
		require.Nil(t, encoder.collisionTracker, "Should not create collision tracker")

		// Finish should succeed
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)

		// Verify no metric names in header
		require.False(t, encoder.header.Flag.HasMetricNames(), "ID mode should not have metric names")
	})
}

// TestNumericEncoder_NameModeOptimization tests that Name mode creates collision tracker
// and tracks metric names properly.
func TestNumericEncoder_NameModeOptimization(t *testing.T) {
	t.Run("NameModeHasCollisionTracker", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Start with Name mode
		err := encoder.StartMetricName("metric.one", 1)
		require.NoError(t, err)

		// Verify collision tracker IS created
		require.NotNil(t, encoder.collisionTracker, "Name mode should create collision tracker")

		// Verify usedIDs is NOT created
		require.Nil(t, encoder.usedIDs, "Name mode should not create usedIDs map")

		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Verify metric name was tracked
		require.Equal(t, 1, encoder.collisionTracker.Count(), "Should track one metric name")
	})

	t.Run("NameModeMultipleMetrics", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Add multiple metrics
		metricNames := []string{"cpu.usage", "memory.usage", "disk.io", "network.rx", "network.tx"}
		for i, name := range metricNames {
			err := encoder.StartMetricName(name, 2)
			require.NoError(t, err)
			err = encoder.AddDataPoint(time.Now().UnixMicro(), float64(i), "")
			require.NoError(t, err)
			err = encoder.AddDataPoint(time.Now().UnixMicro(), float64(i+1), "")
			require.NoError(t, err)
			err = encoder.EndMetric()
			require.NoError(t, err)
		}

		// Verify all names tracked
		require.Equal(t, 5, encoder.collisionTracker.Count(), "Should track all 5 metric names")
		require.Nil(t, encoder.usedIDs, "Should not create usedIDs map")

		// Finish should succeed
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)
	})

	t.Run("NameModeDuplicateNameDetection", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Add first metric
		err := encoder.StartMetricName("cpu.usage", 1)
		require.NoError(t, err)
		err = encoder.AddDataPoint(time.Now().UnixMicro(), 1.0, "")
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		// Try to add duplicate name - should fail
		err = encoder.StartMetricName("cpu.usage", 1)
		require.Error(t, err)
		require.ErrorIs(t, err, errs.ErrMetricAlreadyStarted)
	})
}

// TestNumericEncoder_FinishWithDifferentModes tests Finish() behavior in both modes.
func TestNumericEncoder_FinishWithDifferentModes(t *testing.T) {
	t.Run("FinishIDModeNoMetricNames", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// ID mode - add some metrics
		for i := range 3 {
			err := encoder.StartMetricID(uint64(100+i), 2)
			require.NoError(t, err)
			err = encoder.AddDataPoint(time.Now().UnixMicro(), float64(i), "")
			require.NoError(t, err)
			err = encoder.AddDataPoint(time.Now().UnixMicro(), float64(i+1), "")
			require.NoError(t, err)
			err = encoder.EndMetric()
			require.NoError(t, err)
		}

		// Finish should succeed
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)

		// Verify no metric names in header
		require.False(t, encoder.header.Flag.HasMetricNames(), "ID mode should not have metric names")

		// Verify collision tracker was never created
		require.Nil(t, encoder.collisionTracker, "ID mode should not create collision tracker")
	})

	t.Run("FinishNameModeNoCollision", func(t *testing.T) {
		encoder := createTestEncoder(t)

		// Name mode - add some metrics (no collision)
		for i := range 3 {
			err := encoder.StartMetricName(string(rune('a'+i))+".metric", 2)
			require.NoError(t, err)
			err = encoder.AddDataPoint(time.Now().UnixMicro(), float64(i), "")
			require.NoError(t, err)
			err = encoder.AddDataPoint(time.Now().UnixMicro(), float64(i+1), "")
			require.NoError(t, err)
			err = encoder.EndMetric()
			require.NoError(t, err)
		}

		// Finish should succeed
		blob, err := encoder.Finish()
		require.NoError(t, err)
		require.NotNil(t, blob)

		// Verify collision tracker was created
		require.NotNil(t, encoder.collisionTracker, "Name mode should create collision tracker")

		// No collision, so no metric names payload needed
		require.False(t, encoder.header.Flag.HasMetricNames(), "No collision means no metric names payload")
	})
}

// TestNumericEncoder_TagsDisabled tests encoding/decoding with tags disabled.
func TestNumericEncoder_TagsDisabled(t *testing.T) {
	startTime := time.Now()

	// Create encoder WITHOUT WithTagsEnabled(true) - tags should be disabled by default
	encoder, err := NewNumericEncoder(startTime)
	require.NoError(t, err)

	// Add first metric with tags (should be ignored)
	err = encoder.StartMetricID(12345, 3)
	require.NoError(t, err)

	err = encoder.AddDataPoint(1000, 1.1, "tag1")
	require.NoError(t, err)
	err = encoder.AddDataPoint(2000, 2.2, "tag2")
	require.NoError(t, err)
	err = encoder.AddDataPoint(3000, 3.3, "tag3")
	require.NoError(t, err)

	err = encoder.EndMetric()
	require.NoError(t, err)

	// Add second metric with tags (should be ignored)
	err = encoder.StartMetricID(67890, 2)
	require.NoError(t, err)

	err = encoder.AddDataPoint(4000, 4.4, "tag4")
	require.NoError(t, err)
	err = encoder.AddDataPoint(5000, 5.5, "tag5")
	require.NoError(t, err)

	err = encoder.EndMetric()
	require.NoError(t, err)

	// Finish encoding
	data, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, data)

	// Decode the blob
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	// Verify flag indicates tags are disabled
	require.False(t, blob.HasTag())

	// Verify first metric - timestamps and values should work, tags should be empty
	timestamps := make([]int64, 0, 3)
	values := make([]float64, 0, 3)
	tags := make([]string, 0, 3)

	for idx, dp := range blob.All(12345) {
		require.Less(t, idx, 3)
		timestamps = append(timestamps, dp.Ts)
		values = append(values, dp.Val)
		tags = append(tags, dp.Tag)
	}

	require.Equal(t, []int64{1000, 2000, 3000}, timestamps)
	require.Equal(t, []float64{1.1, 2.2, 3.3}, values)
	require.Equal(t, []string{"", "", ""}, tags) // All tags should be empty

	// Verify second metric
	timestamps = timestamps[:0]
	values = values[:0]
	tags = tags[:0]

	for idx, dp := range blob.All(67890) {
		require.Less(t, idx, 2)
		timestamps = append(timestamps, dp.Ts)
		values = append(values, dp.Val)
		tags = append(tags, dp.Tag)
	}

	require.Equal(t, []int64{4000, 5000}, timestamps)
	require.Equal(t, []float64{4.4, 5.5}, values)
	require.Equal(t, []string{"", ""}, tags) // All tags should be empty

	// Verify AllTags returns empty iterator
	tagCount := 0
	for range blob.AllTags(12345) {
		tagCount++
	}
	require.Equal(t, 0, tagCount)

	// Verify TagAt returns empty string with ok=true when tags are disabled
	tag, ok := blob.TagAt(12345, 0)
	require.True(t, ok, "TagAt should return true for valid index when tags are disabled")
	require.Empty(t, tag, "Tag should be empty when tags are disabled")
}

// TestNumericEncoder_TagsEnabled tests encoding/decoding with tags enabled.
func TestNumericEncoder_TagsEnabled(t *testing.T) {
	startTime := time.Now()

	// Create encoder WITH WithTagsEnabled(true) - tags should be enabled
	encoder, err := NewNumericEncoder(startTime, WithTagsEnabled(true))
	require.NoError(t, err)

	// Add first metric with tags
	err = encoder.StartMetricID(12345, 3)
	require.NoError(t, err)

	err = encoder.AddDataPoint(1000, 1.1, "tag1")
	require.NoError(t, err)
	err = encoder.AddDataPoint(2000, 2.2, "tag2")
	require.NoError(t, err)
	err = encoder.AddDataPoint(3000, 3.3, "tag3")
	require.NoError(t, err)

	err = encoder.EndMetric()
	require.NoError(t, err)

	// Add second metric with tags
	err = encoder.StartMetricID(67890, 2)
	require.NoError(t, err)

	err = encoder.AddDataPoint(4000, 4.4, "tag4")
	require.NoError(t, err)
	err = encoder.AddDataPoint(5000, 5.5, "tag5")
	require.NoError(t, err)

	err = encoder.EndMetric()
	require.NoError(t, err)

	// Finish encoding
	data, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, data)

	// Decode the blob
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	// Verify flag indicates tags are enabled
	require.True(t, blob.HasTag())

	// Verify first metric - all data should be present
	timestamps := make([]int64, 0, 3)
	values := make([]float64, 0, 3)
	tags := make([]string, 0, 3)

	for idx, dp := range blob.All(12345) {
		require.Less(t, idx, 3)
		timestamps = append(timestamps, dp.Ts)
		values = append(values, dp.Val)
		tags = append(tags, dp.Tag)
	}

	require.Equal(t, []int64{1000, 2000, 3000}, timestamps)
	require.Equal(t, []float64{1.1, 2.2, 3.3}, values)
	require.Equal(t, []string{"tag1", "tag2", "tag3"}, tags)

	// Verify second metric
	timestamps = timestamps[:0]
	values = values[:0]
	tags = tags[:0]

	for idx, dp := range blob.All(67890) {
		require.Less(t, idx, 2)
		timestamps = append(timestamps, dp.Ts)
		values = append(values, dp.Val)
		tags = append(tags, dp.Tag)
	}

	require.Equal(t, []int64{4000, 5000}, timestamps)
	require.Equal(t, []float64{4.4, 5.5}, values)
	require.Equal(t, []string{"tag4", "tag5"}, tags)

	// Verify AllTags works
	allTags := make([]string, 0, 3)
	for tag := range blob.AllTags(12345) {
		allTags = append(allTags, tag)
	}
	require.Equal(t, []string{"tag1", "tag2", "tag3"}, allTags)

	// Verify TagAt works
	tag, ok := blob.TagAt(12345, 0)
	require.True(t, ok)
	require.Equal(t, "tag1", tag)

	tag, ok = blob.TagAt(12345, 2)
	require.True(t, ok)
	require.Equal(t, "tag3", tag)
}

// TestNumericEncoder_TagsDisabled_DeltaEncoding tests tags disabled with delta encoding.
func TestNumericEncoder_TagsDisabled_DeltaEncoding(t *testing.T) {
	startTime := time.Now()

	// Create encoder with delta encoding and tags disabled
	encoder, err := NewNumericEncoder(startTime, WithTimestampEncoding(format.TypeDelta))
	require.NoError(t, err)

	// Add metric with tags (should be ignored)
	err = encoder.StartMetricID(12345, 3)
	require.NoError(t, err)

	err = encoder.AddDataPoint(1000, 1.1, "tag1")
	require.NoError(t, err)
	err = encoder.AddDataPoint(2000, 2.2, "tag2")
	require.NoError(t, err)
	err = encoder.AddDataPoint(3000, 3.3, "tag3")
	require.NoError(t, err)

	err = encoder.EndMetric()
	require.NoError(t, err)

	// Finish encoding
	data, err := encoder.Finish()
	require.NoError(t, err)

	// Decode and verify
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	// Verify tags are disabled
	require.False(t, blob.HasTag())

	// Verify data - use All() which calls allDataPointsDeltaRaw
	timestamps := make([]int64, 0, 3)
	values := make([]float64, 0, 3)
	tags := make([]string, 0, 3)

	for idx, dp := range blob.All(12345) {
		require.Less(t, idx, 3)
		timestamps = append(timestamps, dp.Ts)
		values = append(values, dp.Val)
		tags = append(tags, dp.Tag)
	}

	require.Equal(t, []int64{1000, 2000, 3000}, timestamps)
	require.Equal(t, []float64{1.1, 2.2, 3.3}, values)
	require.Equal(t, []string{"", "", ""}, tags) // All tags should be empty
}

// TestNumericEncoder_TagsEnabled_DeltaEncoding tests tags enabled with delta encoding.
func TestNumericEncoder_TagsEnabled_DeltaEncoding(t *testing.T) {
	startTime := time.Now()

	// Create encoder with delta encoding and tags enabled
	encoder, err := NewNumericEncoder(startTime, WithTimestampEncoding(format.TypeDelta), WithTagsEnabled(true))
	require.NoError(t, err)

	// Add metric with tags
	err = encoder.StartMetricID(12345, 3)
	require.NoError(t, err)

	err = encoder.AddDataPoint(1000, 1.1, "tag1")
	require.NoError(t, err)
	err = encoder.AddDataPoint(2000, 2.2, "tag2")
	require.NoError(t, err)
	err = encoder.AddDataPoint(3000, 3.3, "tag3")
	require.NoError(t, err)

	err = encoder.EndMetric()
	require.NoError(t, err)

	// Finish encoding
	data, err := encoder.Finish()
	require.NoError(t, err)

	// Decode and verify
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	// Verify tags are enabled
	require.True(t, blob.HasTag())

	// Verify all data is present - use All() which calls allDataPointsDeltaRaw
	timestamps := make([]int64, 0, 3)
	values := make([]float64, 0, 3)
	tags := make([]string, 0, 3)

	for idx, dp := range blob.All(12345) {
		require.Less(t, idx, 3)
		timestamps = append(timestamps, dp.Ts)
		values = append(values, dp.Val)
		tags = append(tags, dp.Tag)
	}

	require.Equal(t, []int64{1000, 2000, 3000}, timestamps)
	require.Equal(t, []float64{1.1, 2.2, 3.3}, values)
	require.Equal(t, []string{"tag1", "tag2", "tag3"}, tags)
}

// TestNumericEncoder_EmptyTagsOptimization tests the dynamic tag optimization feature.
// When tag support is enabled but all tags are empty, the encoder should automatically
// disable tag support in the final blob to save space and improve decoding performance.
func TestNumericEncoder_EmptyTagsOptimization(t *testing.T) {
	startTime := time.Now()

	t.Run("AllEmptyTags_AddDataPoint", func(t *testing.T) {
		// Create encoder with tags enabled
		encoder, err := NewNumericEncoder(startTime, WithTagsEnabled(true))
		require.NoError(t, err)

		// Add metric with all empty tags using AddDataPoint
		err = encoder.StartMetricID(12345, 3)
		require.NoError(t, err)

		err = encoder.AddDataPoint(1000, 1.1, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(2000, 2.2, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(3000, 3.3, "")
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)

		// Finish encoding
		data, err := encoder.Finish()
		require.NoError(t, err)

		// Decode and verify tag support is DISABLED (optimized away)
		decoder, err := NewNumericDecoder(data)
		require.NoError(t, err)

		blob, err := decoder.Decode()
		require.NoError(t, err)

		// Tag support should be automatically disabled
		require.False(t, blob.HasTag(), "Expected HasTag() to be false when all tags are empty")

		// Verify data is still correct
		timestamps := make([]int64, 0, 3)
		values := make([]float64, 0, 3)

		for _, dp := range blob.All(12345) {
			timestamps = append(timestamps, dp.Ts)
			values = append(values, dp.Val)
			// Tag field should be empty string (default value)
			require.Equal(t, "", dp.Tag)
		}

		require.Equal(t, []int64{1000, 2000, 3000}, timestamps)
		require.Equal(t, []float64{1.1, 2.2, 3.3}, values)
	})

	t.Run("AllEmptyTags_AddDataPoints", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime, WithTagsEnabled(true))
		require.NoError(t, err)

		err = encoder.StartMetricID(12345, 3)
		require.NoError(t, err)

		err = encoder.AddDataPoints(
			[]int64{1000, 2000, 3000},
			[]float64{1.1, 2.2, 3.3},
			[]string{"", "", ""},
		)
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)

		data, err := encoder.Finish()
		require.NoError(t, err)

		decoder, err := NewNumericDecoder(data)
		require.NoError(t, err)

		blob, err := decoder.Decode()
		require.NoError(t, err)

		require.False(t, blob.HasTag())
	})

	t.Run("AllEmptyTags_NoTagsProvided", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime, WithTagsEnabled(true))
		require.NoError(t, err)

		err = encoder.StartMetricID(12345, 3)
		require.NoError(t, err)

		err = encoder.AddDataPoints(
			[]int64{1000, 2000, 3000},
			[]float64{1.1, 2.2, 3.3},
			nil,
		)
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)

		data, err := encoder.Finish()
		require.NoError(t, err)

		decoder, err := NewNumericDecoder(data)
		require.NoError(t, err)

		blob, err := decoder.Decode()
		require.NoError(t, err)

		require.False(t, blob.HasTag())
	})

	t.Run("MixedTags_SomeNonEmpty", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime, WithTagsEnabled(true))
		require.NoError(t, err)

		err = encoder.StartMetricID(12345, 3)
		require.NoError(t, err)

		err = encoder.AddDataPoint(1000, 1.1, "")
		require.NoError(t, err)
		err = encoder.AddDataPoint(2000, 2.2, "tag2")
		require.NoError(t, err)
		err = encoder.AddDataPoint(3000, 3.3, "")
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)

		data, err := encoder.Finish()
		require.NoError(t, err)

		decoder, err := NewNumericDecoder(data)
		require.NoError(t, err)

		blob, err := decoder.Decode()
		require.NoError(t, err)

		require.True(t, blob.HasTag())

		tags := make([]string, 0, 3)
		for _, dp := range blob.All(12345) {
			tags = append(tags, dp.Tag)
		}

		require.Equal(t, []string{"", "tag2", ""}, tags)
	})

	t.Run("AllNonEmptyTags", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime, WithTagsEnabled(true))
		require.NoError(t, err)

		err = encoder.StartMetricID(12345, 3)
		require.NoError(t, err)

		err = encoder.AddDataPoints(
			[]int64{1000, 2000, 3000},
			[]float64{1.1, 2.2, 3.3},
			[]string{"tag1", "tag2", "tag3"},
		)
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)

		data, err := encoder.Finish()
		require.NoError(t, err)

		decoder, err := NewNumericDecoder(data)
		require.NoError(t, err)

		blob, err := decoder.Decode()
		require.NoError(t, err)

		require.True(t, blob.HasTag())

		tags := make([]string, 0, 3)
		for _, dp := range blob.All(12345) {
			tags = append(tags, dp.Tag)
		}

		require.Equal(t, []string{"tag1", "tag2", "tag3"}, tags)
	})

	t.Run("MultipleMetrics_AllEmptyTags", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime, WithTagsEnabled(true))
		require.NoError(t, err)

		for i := range 5 {
			metricID := uint64(10000 + i)
			err = encoder.StartMetricID(metricID, 2)
			require.NoError(t, err)

			err = encoder.AddDataPoints(
				[]int64{1000, 2000},
				[]float64{1.1, 2.2},
				[]string{"", ""},
			)
			require.NoError(t, err)

			err = encoder.EndMetric()
			require.NoError(t, err)
		}

		data, err := encoder.Finish()
		require.NoError(t, err)

		decoder, err := NewNumericDecoder(data)
		require.NoError(t, err)

		blob, err := decoder.Decode()
		require.NoError(t, err)

		require.False(t, blob.HasTag())
	})

	t.Run("MultipleMetrics_OneWithNonEmptyTag", func(t *testing.T) {
		encoder, err := NewNumericEncoder(startTime, WithTagsEnabled(true))
		require.NoError(t, err)

		err = encoder.StartMetricID(10000, 2)
		require.NoError(t, err)
		err = encoder.AddDataPoints(
			[]int64{1000, 2000},
			[]float64{1.1, 2.2},
			[]string{"", ""},
		)
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		err = encoder.StartMetricID(10001, 2)
		require.NoError(t, err)
		err = encoder.AddDataPoints(
			[]int64{1000, 2000},
			[]float64{3.3, 4.4},
			[]string{"", "important"},
		)
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		err = encoder.StartMetricID(10002, 2)
		require.NoError(t, err)
		err = encoder.AddDataPoints(
			[]int64{1000, 2000},
			[]float64{5.5, 6.6},
			[]string{"", ""},
		)
		require.NoError(t, err)
		err = encoder.EndMetric()
		require.NoError(t, err)

		data, err := encoder.Finish()
		require.NoError(t, err)

		decoder, err := NewNumericDecoder(data)
		require.NoError(t, err)

		blob, err := decoder.Decode()
		require.NoError(t, err)

		require.True(t, blob.HasTag())

		tags := make([]string, 0, 2)
		for _, dp := range blob.All(10001) {
			tags = append(tags, dp.Tag)
		}

		require.Equal(t, []string{"", "important"}, tags)
	})
}

// ============================================================================
// Slice Caching Tests (consolidated from numeric_encoder_cache_test.go)
// ============================================================================

// TestNumericEncoder_SliceCaching_MultipleMetrics verifies that slice caching works
// correctly when encoding multiple metrics with AddFromRows in a single encoder.
func TestNumericEncoder_SliceCaching_MultipleMetrics(t *testing.T) {
	type DataPoint struct {
		Timestamp int64
		Value     float64
		Tag       string
	}

	// Create encoder with tags enabled
	encoder, err := NewNumericEncoder(time.Now(), WithTagsEnabled(true))
	require.NoError(t, err)

	// Add 3 metrics with different sizes to test caching and reuse
	metricSizes := []int{10, 20, 5}

	for metricIdx, size := range metricSizes {
		data := make([]DataPoint, size)
		for i := range size {
			data[i] = DataPoint{
				Timestamp: int64(i * 1000),
				Value:     float64(metricIdx*1000 + i),
				Tag:       "host=server1",
			}
		}

		err = encoder.StartMetricID(uint64(metricIdx+1), len(data))
		require.NoError(t, err)

		err = AddFromRows(encoder, data, func(dp DataPoint) (int64, float64, string) {
			return dp.Timestamp, dp.Value, dp.Tag
		})
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	// Finish encoding - this should cleanup cached slices
	blob, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, blob)

	// Decode and verify basic structure
	decoder, err := NewNumericDecoder(blob)
	require.NoError(t, err)

	numericBlob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, 3, numericBlob.MetricCount())

	// Verify each metric has correct length
	for metricIdx, expectedSize := range metricSizes {
		metricID := uint64(metricIdx + 1)
		require.Equal(t, expectedSize, numericBlob.Len(metricID))
	}
}

// TestNumericEncoder_SliceCaching_NoTag verifies slice caching with AddFromRowsNoTag
func TestNumericEncoder_SliceCaching_NoTag(t *testing.T) {
	type DataPoint struct {
		TS  int64
		Val float64
	}

	encoder, err := NewNumericEncoder(time.Now())
	require.NoError(t, err)

	// Add multiple metrics using AddFromRowsNoTag
	for metricID := 1; metricID <= 5; metricID++ {
		data := make([]DataPoint, 10)
		for i := range 10 {
			data[i] = DataPoint{
				TS:  int64(i * 1000),
				Val: float64(metricID*100 + i),
			}
		}

		err = encoder.StartMetricID(uint64(metricID), len(data))
		require.NoError(t, err)

		err = AddFromRowsNoTag(encoder, data, func(dp DataPoint) (int64, float64) {
			return dp.TS, dp.Val
		})
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	blob, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, blob)

	// Decode and verify
	decoder, err := NewNumericDecoder(blob)
	require.NoError(t, err)

	numericBlob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, 5, numericBlob.MetricCount())
}

// TestNumericEncoder_SliceCaching_GrowthScenario tests the slice growth when
// encountering progressively larger metrics
func TestNumericEncoder_SliceCaching_GrowthScenario(t *testing.T) {
	type DataPoint struct {
		Timestamp int64
		Value     float64
		Tag       string
	}

	encoder, err := NewNumericEncoder(time.Now(), WithTagsEnabled(true))
	require.NoError(t, err)

	// Add metrics with progressively increasing sizes to test growth
	sizes := []int{10, 20, 50, 100, 25} // Last one smaller to test reuse

	for metricIdx, size := range sizes {
		data := make([]DataPoint, size)
		for i := range size {
			data[i] = DataPoint{
				Timestamp: int64(i * 1000),
				Value:     float64(metricIdx*1000 + i),
				Tag:       "tag",
			}
		}

		err = encoder.StartMetricID(uint64(metricIdx+1), len(data))
		require.NoError(t, err)

		err = AddFromRows(encoder, data, func(dp DataPoint) (int64, float64, string) {
			return dp.Timestamp, dp.Value, dp.Tag
		})
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	blob, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, blob)

	// Decode and verify all metrics
	decoder, err := NewNumericDecoder(blob)
	require.NoError(t, err)

	numericBlob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, len(sizes), numericBlob.MetricCount())

	// Verify each metric has correct size
	for i, expectedSize := range sizes {
		metricID := uint64(i + 1)
		require.Equal(t, expectedSize, numericBlob.Len(metricID))
	}
}

// TestNumericEncoder_SliceCaching_LargeBatching tests the batching mechanism
// when metrics exceed maxCachedSliceSize (512)
func TestNumericEncoder_SliceCaching_LargeBatching(t *testing.T) {
	type DataPoint struct {
		Timestamp int64
		Value     float64
		Tag       string
	}

	encoder, err := NewNumericEncoder(time.Now(), WithTagsEnabled(true))
	require.NoError(t, err)

	// Test various sizes around and above the batch threshold
	testSizes := []int{
		500,  // Below threshold - single batch
		512,  // Exactly threshold - single batch
		513,  // Just over threshold - two batches
		1000, // Multiple batches
		1536, // Three batches (512 × 3)
		2000, // Uneven batches
	}

	for idx, size := range testSizes {
		data := make([]DataPoint, size)
		for i := range size {
			data[i] = DataPoint{
				Timestamp: int64(i * 1000),
				Value:     float64(idx*10000 + i),
				Tag:       "tag",
			}
		}

		err = encoder.StartMetricID(uint64(idx+1), len(data))
		require.NoError(t, err)

		err = AddFromRows(encoder, data, func(dp DataPoint) (int64, float64, string) {
			return dp.Timestamp, dp.Value, dp.Tag
		})
		require.NoError(t, err)

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	blob, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, blob)

	// Decode and verify all data was correctly batched
	decoder, err := NewNumericDecoder(blob)
	require.NoError(t, err)

	numericBlob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, len(testSizes), numericBlob.MetricCount())

	// Verify each metric has correct size and all data is present
	for i, expectedSize := range testSizes {
		metricID := uint64(i + 1)
		require.Equal(t, expectedSize, numericBlob.Len(metricID), "metric %d should have %d points", metricID, expectedSize)

		// Verify data integrity for a sample
		count := 0
		for _, dp := range numericBlob.All(metricID) {
			require.Equal(t, int64(count*1000), dp.Ts)
			require.Equal(t, float64(i*10000+count), dp.Val)
			require.Equal(t, "tag", dp.Tag)
			count++
		}
		require.Equal(t, expectedSize, count)
	}
}

// TestNumericEncoder_SliceCaching_NoTag_LargeBatching tests batching with AddFromRowsNoTag
func TestNumericEncoder_SliceCaching_NoTag_LargeBatching(t *testing.T) {
	type DataPoint struct {
		TS  int64
		Val float64
	}

	encoder, err := NewNumericEncoder(time.Now())
	require.NoError(t, err)

	// Test large metric (over batch threshold)
	size := 1500
	data := make([]DataPoint, size)
	for i := range size {
		data[i] = DataPoint{
			TS:  int64(i * 1000),
			Val: float64(i) + 0.5,
		}
	}

	err = encoder.StartMetricID(1, len(data))
	require.NoError(t, err)

	err = AddFromRowsNoTag(encoder, data, func(dp DataPoint) (int64, float64) {
		return dp.TS, dp.Val
	})
	require.NoError(t, err)

	err = encoder.EndMetric()
	require.NoError(t, err)

	blob, err := encoder.Finish()
	require.NoError(t, err)
	require.NotEmpty(t, blob)

	// Decode and verify
	decoder, err := NewNumericDecoder(blob)
	require.NoError(t, err)

	numericBlob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, 1, numericBlob.MetricCount())
	require.Equal(t, size, numericBlob.Len(1))

	// Verify data integrity
	count := 0
	for _, dp := range numericBlob.All(1) {
		require.Equal(t, int64(count*1000), dp.Ts)
		require.Equal(t, float64(count)+0.5, dp.Val)
		count++
	}
	require.Equal(t, size, count)
}

// ============================================================================
// AddFromRows Tests (consolidated from numeric_encoder_rows_test.go)
// ============================================================================

// Test types for row-based data
type testMeasurement struct {
	Timestamp time.Time
	Value     float64
	Tag       string
}

type testDataPoint struct {
	TS  int64
	Val float64
}

func TestAddFromRows(t *testing.T) {
	tests := []struct {
		name        string
		rows        []testMeasurement
		expectError bool
	}{
		{
			name: "single row",
			rows: []testMeasurement{
				{Timestamp: time.UnixMicro(1000000), Value: 42.5, Tag: "host=server1"},
			},
			expectError: false,
		},
		{
			name: "multiple rows",
			rows: []testMeasurement{
				{Timestamp: time.UnixMicro(1000000), Value: 42.5, Tag: "host=server1"},
				{Timestamp: time.UnixMicro(2000000), Value: 43.2, Tag: "host=server1"},
				{Timestamp: time.UnixMicro(3000000), Value: 44.1, Tag: "host=server2"},
			},
			expectError: false,
		},
		{
			name:        "empty rows",
			rows:        []testMeasurement{},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoder, err := NewNumericEncoder(time.Now())
			require.NoError(t, err)

			if len(tt.rows) == 0 {
				// Can't start metric with 0 data points, just verify empty input handling
				err = AddFromRows(encoder, tt.rows, func(m testMeasurement) (int64, float64, string) {
					return m.Timestamp.UnixMicro(), m.Value, m.Tag
				})
				require.NoError(t, err)

				return
			}

			err = encoder.StartMetricName("test.metric", len(tt.rows))
			require.NoError(t, err)

			err = AddFromRows(encoder, tt.rows, func(m testMeasurement) (int64, float64, string) {
				return m.Timestamp.UnixMicro(), m.Value, m.Tag
			})

			if tt.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			err = encoder.EndMetric()
			require.NoError(t, err)

			data, err := encoder.Finish()
			require.NoError(t, err)
			require.NotEmpty(t, data)
		})
	}
}

func TestAddFromRowsNoTag(t *testing.T) {
	tests := []struct {
		name        string
		rows        []testDataPoint
		expectError bool
	}{
		{
			name: "single row",
			rows: []testDataPoint{
				{TS: 1000000, Val: 100.5},
			},
			expectError: false,
		},
		{
			name: "multiple rows",
			rows: []testDataPoint{
				{TS: 1000000, Val: 100.5},
				{TS: 2000000, Val: 101.2},
				{TS: 3000000, Val: 102.1},
			},
			expectError: false,
		},
		{
			name:        "empty rows",
			rows:        []testDataPoint{},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoder, err := NewNumericEncoder(time.Now())
			require.NoError(t, err)

			if len(tt.rows) == 0 {
				// Can't start metric with 0 data points, just verify empty input handling
				err = AddFromRowsNoTag(encoder, tt.rows, func(p testDataPoint) (int64, float64) {
					return p.TS, p.Val
				})
				require.NoError(t, err)

				return
			}

			err = encoder.StartMetricName("test.metric", len(tt.rows))
			require.NoError(t, err)

			err = AddFromRowsNoTag(encoder, tt.rows, func(p testDataPoint) (int64, float64) {
				return p.TS, p.Val
			})

			if tt.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			err = encoder.EndMetric()
			require.NoError(t, err)

			data, err := encoder.Finish()
			require.NoError(t, err)
			require.NotEmpty(t, data)
		})
	}
}

func TestAddFromRows_VariousTypes(t *testing.T) {
	t.Run("struct with pointer fields", func(t *testing.T) {
		type MeasurementPtr struct {
			TS  *int64
			Val *float64
			Tag *string
		}

		ts1 := int64(1000000)
		val1 := 42.5
		tag1 := "test"
		rows := []MeasurementPtr{
			{TS: &ts1, Val: &val1, Tag: &tag1},
		}

		encoder, err := NewNumericEncoder(time.Now())
		require.NoError(t, err)

		err = encoder.StartMetricName("test.metric", len(rows))
		require.NoError(t, err)

		err = AddFromRows(encoder, rows, func(m MeasurementPtr) (int64, float64, string) {
			return *m.TS, *m.Val, *m.Tag
		})
		require.NoError(t, err)
	})

	t.Run("map type", func(t *testing.T) {
		rows := []map[string]any{
			{"ts": int64(1000000), "val": 42.5, "tag": "test1"},
			{"ts": int64(2000000), "val": 43.2, "tag": "test2"},
		}

		encoder, err := NewNumericEncoder(time.Now())
		require.NoError(t, err)

		err = encoder.StartMetricName("test.metric", len(rows))
		require.NoError(t, err)

		err = AddFromRows(encoder, rows, func(m map[string]any) (int64, float64, string) {
			ts, tsOK := m["ts"].(int64)
			val, valOK := m["val"].(float64)
			tag, tagOK := m["tag"].(string)
			require.True(t, tsOK && valOK && tagOK, "type assertion failed")

			return ts, val, tag
		})
		require.NoError(t, err)
	})

	t.Run("pointer to struct", func(t *testing.T) {
		rows := []*testMeasurement{
			{Timestamp: time.UnixMicro(1000000), Value: 42.5, Tag: "test1"},
			{Timestamp: time.UnixMicro(2000000), Value: 43.2, Tag: "test2"},
		}

		encoder, err := NewNumericEncoder(time.Now())
		require.NoError(t, err)

		err = encoder.StartMetricName("test.metric", len(rows))
		require.NoError(t, err)

		err = AddFromRows(encoder, rows, func(m *testMeasurement) (int64, float64, string) {
			return m.Timestamp.UnixMicro(), m.Value, m.Tag
		})
		require.NoError(t, err)
	})
}

func TestAddFromRows_DataIntegrity(t *testing.T) {
	// Create test data
	rows := []testMeasurement{
		{Timestamp: time.UnixMicro(1000000), Value: 42.5, Tag: "host=server1"},
		{Timestamp: time.UnixMicro(2000000), Value: 43.2, Tag: "host=server2"},
		{Timestamp: time.UnixMicro(3000000), Value: 44.1, Tag: "host=server3"},
	}

	// Encode with AddFromRows - enable tag support
	encoder, err := NewNumericEncoder(time.Now(), WithTagsEnabled(true))
	require.NoError(t, err)

	err = encoder.StartMetricName("test.metric", len(rows))
	require.NoError(t, err)

	err = AddFromRows(encoder, rows, func(m testMeasurement) (int64, float64, string) {
		return m.Timestamp.UnixMicro(), m.Value, m.Tag
	})
	require.NoError(t, err)

	err = encoder.EndMetric()
	require.NoError(t, err)

	data, err := encoder.Finish()
	require.NoError(t, err)

	// Decode and verify data
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)

	materialized := blob.Materialize()
	require.Equal(t, 1, materialized.MetricCount())

	metricIDs := materialized.MetricIDs()
	require.Len(t, metricIDs, 1)

	metricID := metricIDs[0]

	// Verify all values match
	require.Equal(t, len(rows), materialized.DataPointCount(metricID))
	for i, row := range rows {
		ts, ok := materialized.TimestampAt(metricID, i)
		require.True(t, ok)
		require.Equal(t, row.Timestamp.UnixMicro(), ts)

		val, ok := materialized.ValueAt(metricID, i)
		require.True(t, ok)
		require.Equal(t, row.Value, val)

		tag, ok := materialized.TagAt(metricID, i)
		require.True(t, ok)
		require.Equal(t, row.Tag, tag)
	}
}

// ==============================================================================
// Adaptive Index Entry (V2 Format Selection) Tests
// ==============================================================================

// TestNumericEncoder_V1_DeltaGuardPreserved verifies that V1 rejects data point counts
// that would overflow uint16 offset deltas at StartMetricID time (fail-fast).
func TestNumericEncoder_V1_DeltaGuardPreserved(t *testing.T) {
	startTime := time.Now()
	// Raw encoding: MaxDataPoints() = 65535 / 8 = 8191
	numPoints := 8192

	encoder, err := NewNumericEncoder(startTime,
		WithTimestampEncoding(format.TypeRaw),
		WithValueEncoding(format.TypeRaw),
		WithTimestampCompression(format.CompressionNone),
		WithValueCompression(format.CompressionNone),
	)
	require.NoError(t, err)

	require.Equal(t, section.NumericMaxOffset/8, encoder.MaxDataPoints())

	err = encoder.StartMetricID(1001, numPoints)
	require.Error(t, err)
	require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
}

func TestValidateBlobSize(t *testing.T) {
	type testCase struct {
		name     string
		blobSize int
		wantErr  bool
	}

	tests := []testCase{
		{name: "below limit", blobSize: maxBlobBytes - 1, wantErr: false},
		{name: "at limit", blobSize: maxBlobBytes, wantErr: false},
	}

	// On 32-bit platforms maxBlobBytes equals math.MaxInt,
	// so no int is above the limit.
	limit := maxBlobBytes
	if limit < math.MaxInt {
		tests = append(tests, testCase{name: "above limit", blobSize: limit + 1, wantErr: true})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBlobSize(tt.blobSize)
			if tt.wantErr {
				require.Error(t, err)
				require.ErrorIs(t, err, errs.ErrBlobSizeExceedsLimit)

				return
			}

			require.NoError(t, err)
		})
	}
}

// TestNumericEncoder_V2AdaptiveIndexFormat verifies that the V2 encoder automatically
// selects compact (0xEA20, 16B entries) or extended (0xEA30, 32B entries) based on
// per-metric offset deltas and data point counts, and that all formats decode correctly.
//
// Test matrix:
//
//	| Encoding       | Metrics              | Trigger     | Expected |
//	|----------------|----------------------|-------------|----------|
//	| raw            | 1×8191               | none        | compact  |
//	| raw            | 5 varied (10–1000)   | none        | compact  |
//	| delta+gorilla  | 4 varied (5–200)     | none        | compact  |
//	| raw            | 2×8192               | offset      | extended |
//	| raw            | [5, 9000, 3]         | offset (1)  | extended |
//	| delta+gorilla  | 1×70000              | count       | extended |
//	| delta+gorilla  | [100, 70000, 50, 500]| count (1)   | extended |
func TestNumericEncoder_V2AdaptiveIndexFormat(t *testing.T) {
	type metricSpec struct {
		id     uint64
		points int
		value  float64
	}

	tests := []struct {
		name      string
		tsEnc     format.EncodingType
		valEnc    format.EncodingType
		metrics   []metricSpec
		wantMagic uint16
	}{
		// --- Compact mode (0xEA20): all deltas and counts fit in uint16 ---
		{
			name:  "compact/raw/single metric at offset boundary",
			tsEnc: format.TypeRaw, valEnc: format.TypeRaw,
			// 8191 × 8 bytes = 65528 ≤ 65535 (NumericMaxOffset)
			metrics:   []metricSpec{{id: 1001, points: 8191, value: 1.0}},
			wantMagic: section.MagicNumericV2Opt,
		},
		{
			name:  "compact/raw/multiple metrics varying sizes",
			tsEnc: format.TypeRaw, valEnc: format.TypeRaw,
			metrics: []metricSpec{
				{id: 1001, points: 10, value: 1.0},
				{id: 1002, points: 500, value: 2.0},
				{id: 1003, points: 1, value: 3.0},
				{id: 1004, points: 1000, value: 4.0},
				{id: 1005, points: 50, value: 5.0},
			},
			wantMagic: section.MagicNumericV2Opt,
		},
		{
			name:  "compact/delta+gorilla/multiple metrics varying sizes",
			tsEnc: format.TypeDelta, valEnc: format.TypeGorilla,
			metrics: []metricSpec{
				{id: 1001, points: 5, value: 10.0},
				{id: 1002, points: 200, value: 20.0},
				{id: 1003, points: 50, value: 30.0},
				{id: 1004, points: 100, value: 40.0},
			},
			wantMagic: section.MagicNumericV2Opt,
		},
		// --- Extended mode (0xEA30): offset delta exceeds uint16 ---
		{
			name:  "extended/raw/offset trigger/uniform large metrics",
			tsEnc: format.TypeRaw, valEnc: format.TypeRaw,
			// 8192 × 8 bytes = 65536 > 65535
			metrics: []metricSpec{
				{id: 1001, points: 8192, value: 1.5},
				{id: 1002, points: 8192, value: 2.5},
			},
			wantMagic: section.MagicNumericV2ExtOpt,
		},
		{
			name:  "extended/raw/offset trigger/one large among small",
			tsEnc: format.TypeRaw, valEnc: format.TypeRaw,
			// Metric 1002: 9000 × 8 = 72000 > 65535
			metrics: []metricSpec{
				{id: 1001, points: 5, value: 1.0},
				{id: 1002, points: 9000, value: 3.14},
				{id: 1003, points: 3, value: 0.5},
			},
			wantMagic: section.MagicNumericV2ExtOpt,
		},
		// --- Extended mode (0xEA30): count exceeds uint16 ---
		{
			name:  "extended/delta+gorilla/count trigger/single metric",
			tsEnc: format.TypeDelta, valEnc: format.TypeGorilla,
			// 70000 > 65535; delta+gorilla keeps offset deltas small (constant values)
			metrics:   []metricSpec{{id: 1001, points: 70_000, value: 42.0}},
			wantMagic: section.MagicNumericV2ExtOpt,
		},
		{
			name:  "extended/delta+gorilla/count trigger/one large among small",
			tsEnc: format.TypeDelta, valEnc: format.TypeGorilla,
			// Metric 3002: 70000 > 65535; others well within uint16
			metrics: []metricSpec{
				{id: 3001, points: 100, value: 1.1},
				{id: 3002, points: 70_000, value: 2.2},
				{id: 3003, points: 50, value: 3.3},
				{id: 3004, points: 500, value: 4.4},
			},
			wantMagic: section.MagicNumericV2ExtOpt,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startTime := time.Now()
			encoder, err := NewNumericEncoder(startTime,
				WithTimestampEncoding(tt.tsEnc),
				WithValueEncoding(tt.valEnc),
				WithTimestampCompression(format.CompressionNone),
				WithValueCompression(format.CompressionNone),
				WithBlobLayoutV2(),
			)
			require.NoError(t, err)

			// Encode all metrics
			baseTS := startTime.UnixMicro()
			for _, m := range tt.metrics {
				err = encoder.StartMetricID(m.id, m.points)
				require.NoError(t, err)

				for i := range m.points {
					err = encoder.AddDataPoint(baseTS+int64(i)*1_000_000, m.value, "")
					require.NoError(t, err)
				}
				err = encoder.EndMetric()
				require.NoError(t, err)
			}

			data, err := encoder.Finish()
			require.NoError(t, err)

			// Verify format selection
			options := uint16(data[0]) | (uint16(data[1]) << 8)
			magic := options & section.MagicNumberMask
			require.Equal(t, tt.wantMagic, magic)

			// Decode and verify round-trip
			decoder, err := NewNumericDecoder(data)
			require.NoError(t, err)

			blob, err := decoder.Decode()
			require.NoError(t, err)
			require.Equal(t, len(tt.metrics), blob.MetricCount())

			// Verify data: full check for ≤10k points, spot-check for larger
			for _, m := range tt.metrics {
				if m.points <= 10_000 {
					for i := range m.points {
						ts, ok := blob.TimestampAt(m.id, i)
						require.True(t, ok, "metric %d, point %d", m.id, i)
						require.Equal(t, baseTS+int64(i)*1_000_000, ts)

						val, ok := blob.ValueAt(m.id, i)
						require.True(t, ok, "metric %d, point %d", m.id, i)
						require.InDelta(t, m.value, val, 1e-10)
					}
				} else {
					checkIdxs := []int{0, m.points / 4, m.points / 2, 3 * m.points / 4, m.points - 1}
					for _, idx := range checkIdxs {
						ts, ok := blob.TimestampAt(m.id, idx)
						require.True(t, ok, "metric %d, point %d", m.id, idx)
						require.Equal(t, baseTS+int64(idx)*1_000_000, ts)

						val, ok := blob.ValueAt(m.id, idx)
						require.True(t, ok, "metric %d, point %d", m.id, idx)
						require.InDelta(t, m.value, val, 1e-10)
					}
				}
			}
		})
	}
}

// TestNumericEncoder_V2_LastMetricLargePayloadSortPromotesExtended verifies that when the
// last metric (in insertion order) has a payload exceeding uint16 range, sorting by MetricID
// correctly promotes to extended format. Before sorting, the last metric's payload size is
// implicit (not stored in any entry's delta). After sorting, it can move to a non-last
// position, making its large payload appear as an explicit delta that would overflow uint16
// in compact format.
func TestNumericEncoder_V2_LastMetricLargePayloadSortPromotesExtended(t *testing.T) {
	startTime := time.Now()
	baseTS := startTime.UnixMicro()

	encoder, err := NewNumericEncoder(startTime,
		WithTimestampEncoding(format.TypeRaw),
		WithValueEncoding(format.TypeRaw),
		WithTimestampCompression(format.CompressionNone),
		WithValueCompression(format.CompressionNone),
		WithBlobLayoutV2(),
	)
	require.NoError(t, err)

	// Insert metrics so the large one is LAST in insertion order but has the LOWEST MetricID.
	// After sorting by MetricID, it moves from last (implicit delta) to first position,
	// making its 72000-byte payload appear as entry[1]'s explicit delta.
	//
	// Insertion order: {5000: 5pts}, {3000: 3pts}, {1000: 9000pts}
	// Sorted order:    {1000: 9000pts}, {3000: 3pts}, {5000: 5pts}
	// Post-sort deltas: entry[0]=0, entry[1]=9000×8=72000 (>65535!), entry[2]=3×8=24
	type metricSpec struct {
		id     uint64
		points int
		value  float64
	}
	metrics := []metricSpec{
		{id: 5000, points: 5, value: 1.0},    // 5 × 8 = 40 bytes per stream
		{id: 3000, points: 3, value: 2.0},    // 3 × 8 = 24 bytes per stream
		{id: 1000, points: 9000, value: 3.0}, // 9000 × 8 = 72000 bytes > 65535
	}

	for _, m := range metrics {
		err = encoder.StartMetricID(m.id, m.points)
		require.NoError(t, err)

		for i := range m.points {
			err = encoder.AddDataPoint(baseTS+int64(i)*1_000_000, m.value, "")
			require.NoError(t, err)
		}
		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	data, err := encoder.Finish()
	require.NoError(t, err)

	// Must select extended (0xEA30) because after sorting, metric 1000's 72000-byte
	// payload becomes an explicit delta exceeding uint16.
	options := uint16(data[0]) | (uint16(data[1]) << 8)
	magic := options & section.MagicNumberMask
	require.Equal(t, uint16(section.MagicNumericV2ExtOpt), magic,
		"expected extended format 0xEA30: last-inserted large metric must trigger upgrade after sort")

	// Verify round-trip decode
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, len(metrics), blob.MetricCount())

	// Verify all metrics decode correctly (sorted order: 1000, 3000, 5000)
	for _, m := range metrics {
		for i := range m.points {
			ts, ok := blob.TimestampAt(m.id, i)
			require.True(t, ok, "metric %d, point %d", m.id, i)
			require.Equal(t, baseTS+int64(i)*1_000_000, ts)

			val, ok := blob.ValueAt(m.id, i)
			require.True(t, ok, "metric %d, point %d", m.id, i)
			require.InDelta(t, m.value, val, 1e-10)
		}
	}
}

func TestNumericEncoder_V2ExtendedWithSharedTimestamps(t *testing.T) {
	startTime := time.Now()
	baseTS := startTime.UnixMicro()

	encoder, err := NewNumericEncoder(startTime,
		WithTimestampEncoding(format.TypeDelta),
		WithValueEncoding(format.TypeGorilla),
		WithTimestampCompression(format.CompressionNone),
		WithValueCompression(format.CompressionNone),
		WithBlobLayoutV2(),
		WithSharedTimestamps(),
	)
	require.NoError(t, err)

	numPoints := 70_000 // exceeds uint16, triggers extended mode via count
	interval := int64(1_000_000)
	metricIDs := []uint64{1001, 1002, 1003}

	// All metrics share identical timestamps — triggers shared timestamp deduplication.
	// Count > 65535 triggers extended index entry selection (0xEA30, 32B entries).
	for _, metricID := range metricIDs {
		err = encoder.StartMetricID(metricID, numPoints)
		require.NoError(t, err)

		for i := range numPoints {
			err = encoder.AddDataPoint(baseTS+int64(i)*interval, float64(metricID), "")
			require.NoError(t, err)
		}

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	data, err := encoder.Finish()
	require.NoError(t, err)

	// Verify magic is extended (0xEA30)
	options := uint16(data[0]) | (uint16(data[1]) << 8)
	magic := options & section.MagicNumberMask
	require.Equal(t, uint16(section.MagicNumericV2ExtOpt), magic, "expected extended format 0xEA30")

	// Verify shared timestamps flag is set
	require.NotZero(t, options&section.SharedTimestampsMask, "expected shared timestamps flag")

	// Decode and verify round-trip
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, len(metricIDs), blob.MetricCount())

	// Spot-check data points for each metric
	for _, metricID := range metricIDs {
		checkIdxs := []int{0, numPoints / 4, numPoints / 2, 3 * numPoints / 4, numPoints - 1}
		for _, idx := range checkIdxs {
			ts, ok := blob.TimestampAt(metricID, idx)
			require.True(t, ok, "metric %d, point %d", metricID, idx)
			require.Equal(t, baseTS+int64(idx)*interval, ts)

			val, ok := blob.ValueAt(metricID, idx)
			require.True(t, ok, "metric %d, point %d", metricID, idx)
			require.InDelta(t, float64(metricID), val, 1e-10)
		}
	}
}

// TestNumericEncoder_V2MaxDeltaChainStaysCompact verifies that many metrics whose
// individual offset deltas are each below math.MaxUint16, but whose cumulative sum
// far exceeds math.MaxUint16, stay in Compact mode (since delta encoding means each
// individual delta must fit, not the sum).
func TestNumericEncoder_V2MaxDeltaChainStaysCompact(t *testing.T) {
	startTime := time.Now()
	baseTS := startTime.UnixMicro()

	encoder, err := NewNumericEncoder(startTime,
		WithTimestampEncoding(format.TypeRaw),
		WithValueEncoding(format.TypeRaw),
		WithBlobLayoutV2(),
	)
	require.NoError(t, err)

	// 8191 points × 8 bytes/point = 65528 bytes per metric, just below uint16 max (65535).
	// 10 such metrics → cumulative offset = 655,280, far exceeding uint16.
	// Each delta is 65528, which fits in uint16, so compact mode should be selected.
	numMetrics := 10
	pointsPerMetric := 8191

	for i := range numMetrics {
		metricID := uint64(2001 + i)
		err = encoder.StartMetricID(metricID, pointsPerMetric)
		require.NoError(t, err)

		for j := range pointsPerMetric {
			err = encoder.AddDataPoint(baseTS+int64(j)*1_000_000, float64(i)+0.5, "")
			require.NoError(t, err)
		}

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	data, err := encoder.Finish()
	require.NoError(t, err)

	// Verify magic is compact (0xEA20), not extended
	options := uint16(data[0]) | (uint16(data[1]) << 8)
	magic := options & section.MagicNumberMask
	require.Equal(t, uint16(section.MagicNumericV2Opt), magic, "expected compact format 0xEA20")

	// Verify round-trip decode
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, numMetrics, blob.MetricCount())

	// Spot-check first and last metric
	for _, idx := range []int{0, numMetrics - 1} {
		metricID := uint64(2001 + idx)
		ts, ok := blob.TimestampAt(metricID, 0)
		require.True(t, ok)
		require.Equal(t, baseTS, ts)

		val, ok := blob.ValueAt(metricID, pointsPerMetric-1)
		require.True(t, ok)
		require.InDelta(t, float64(idx)+0.5, val, 1e-10)
	}
}

// TestNumericEncoder_V2SingleTriggerExtended verifies that when 100 metrics are encoded
// and only the 50th has a delta exceeding uint16, the entire blob switches to Extended mode.
func TestNumericEncoder_V2SingleTriggerExtended(t *testing.T) {
	startTime := time.Now()
	baseTS := startTime.UnixMicro()

	encoder, err := NewNumericEncoder(startTime,
		WithTimestampEncoding(format.TypeRaw),
		WithValueEncoding(format.TypeRaw),
		WithBlobLayoutV2(),
	)
	require.NoError(t, err)

	numMetrics := 100
	for i := range numMetrics {
		metricID := uint64(4001 + i)
		var points int
		if i == 49 { // 50th metric (0-indexed)
			// 8192 × 8 = 65536, exceeds uint16 max by 1
			points = 8192
		} else {
			points = 10
		}

		err = encoder.StartMetricID(metricID, points)
		require.NoError(t, err)

		for j := range points {
			err = encoder.AddDataPoint(baseTS+int64(j)*1_000_000, float64(metricID), "")
			require.NoError(t, err)
		}

		err = encoder.EndMetric()
		require.NoError(t, err)
	}

	data, err := encoder.Finish()
	require.NoError(t, err)

	// Verify magic is extended (0xEA30) because the 50th metric triggers it
	options := uint16(data[0]) | (uint16(data[1]) << 8)
	magic := options & section.MagicNumberMask
	require.Equal(t, uint16(section.MagicNumericV2ExtOpt), magic, "expected extended format 0xEA30")

	// Verify round-trip decode
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, numMetrics, blob.MetricCount())

	// Verify the trigger metric (50th)
	triggerID := uint64(4050)
	ts, ok := blob.TimestampAt(triggerID, 8191)
	require.True(t, ok)
	require.Equal(t, baseTS+int64(8191)*1_000_000, ts)
}

// TestNumericEncoder_V2CountTriggerExtended verifies that a single metric with
// Count = 65536 (exceeding uint16 max) triggers Extended mode.
func TestNumericEncoder_V2CountTriggerExtended(t *testing.T) {
	startTime := time.Now()
	baseTS := startTime.UnixMicro()

	encoder, err := NewNumericEncoder(startTime,
		WithTimestampEncoding(format.TypeDelta),
		WithValueEncoding(format.TypeGorilla),
		WithBlobLayoutV2(),
	)
	require.NoError(t, err)

	numPoints := 65536 // exactly one over uint16 max (65535)
	metricID := uint64(5001)

	err = encoder.StartMetricID(metricID, numPoints)
	require.NoError(t, err)

	for i := range numPoints {
		err = encoder.AddDataPoint(baseTS+int64(i)*1_000_000, 99.9, "")
		require.NoError(t, err)
	}

	err = encoder.EndMetric()
	require.NoError(t, err)

	data, err := encoder.Finish()
	require.NoError(t, err)

	// Verify magic is extended (0xEA30) because count exceeds uint16
	options := uint16(data[0]) | (uint16(data[1]) << 8)
	magic := options & section.MagicNumberMask
	require.Equal(t, uint16(section.MagicNumericV2ExtOpt), magic, "expected extended format 0xEA30")

	// Verify round-trip decode
	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)

	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, 1, blob.MetricCount())

	// Spot-check first and last points
	ts, ok := blob.TimestampAt(metricID, 0)
	require.True(t, ok)
	require.Equal(t, baseTS, ts)

	ts, ok = blob.TimestampAt(metricID, numPoints-1)
	require.True(t, ok)
	require.Equal(t, baseTS+int64(numPoints-1)*1_000_000, ts)

	val, ok := blob.ValueAt(metricID, numPoints/2)
	require.True(t, ok)
	require.InDelta(t, 99.9, val, 1e-10)
}

func TestNumericEncoder_ALP(t *testing.T) {
	enc, err := NewNumericEncoder(time.Now(), WithValueEncoding(format.TypeALP))
	require.NoError(t, err)
	require.NoError(t, enc.StartMetricID(1, 3))
	require.NoError(t, enc.AddDataPoints([]int64{1, 2, 3}, []float64{1.5, 2.5, 3.5}, nil))
	require.NoError(t, enc.EndMetric())
	_, err = enc.Finish()
	require.NoError(t, err)
}

func encodePointAPIFixture(
	t *testing.T,
	tsEnc, valEnc format.EncodingType,
	hasTag bool,
	points int,
	mixed bool,
	bigEndian bool,
) []byte {
	t.Helper()
	opts := []NumericEncoderOption{
		WithTimestampEncoding(tsEnc),
		WithValueEncoding(valEnc),
		WithTagsEnabled(hasTag),
	}
	if bigEndian {
		opts = append(opts, WithBigEndian())
	} else {
		opts = append(opts, WithLittleEndian())
	}
	enc, err := NewNumericEncoder(time.Unix(1_700_000_000, 0).UTC(), opts...)
	require.NoError(t, err)
	require.NoError(t, enc.StartMetricID(1, points))

	timestamps := make([]int64, points)
	values := make([]float64, points)
	tags := make([]string, points)
	for i := range points {
		timestamps[i] = 1_700_000_000_000_000 + int64(i)*1_000_000 + int64((i*31)%997)
		if i%31 == 0 {
			values[i] = math.Pi * float64(i+1)
		} else {
			values[i] = float64(i*17) / 100
		}
		if hasTag && i%3 == 0 {
			tags[i] = "host=a"
		}
	}

	if mixed {
		first := min(13, points)
		for i := range first {
			require.NoError(t, enc.AddDataPoint(timestamps[i], values[i], tags[i]))
		}
		second := min(first+17, points)
		require.NoError(t, enc.AddDataPoints(timestamps[first:second], values[first:second], tags[first:second]))
		for i := second; i < points; i++ {
			require.NoError(t, enc.AddDataPoint(timestamps[i], values[i], tags[i]))
		}
	} else {
		require.NoError(t, enc.AddDataPoints(timestamps, values, tags))
	}

	require.NoError(t, enc.EndMetric())
	data, err := enc.Finish()
	require.NoError(t, err)

	return data
}

// TestNewNumericEncoder_DefaultEncoding pins the documented defaults of an
// encoder built without options: Delta timestamps, Gorilla values, and no
// compression on either payload.
func TestNewNumericEncoder_DefaultEncoding(t *testing.T) {
	enc, err := NewNumericEncoder(time.Unix(1_700_000_000, 0).UTC())
	require.NoError(t, err)
	require.NoError(t, enc.StartMetricID(1, 2))
	require.NoError(t, enc.AddDataPoint(1_700_000_000_000_000, 1.5, ""))
	require.NoError(t, enc.AddDataPoint(1_700_000_001_000_000, 2.5, ""))
	require.NoError(t, enc.EndMetric())
	data, err := enc.Finish()
	require.NoError(t, err)

	var header section.NumericHeader
	require.NoError(t, header.Parse(data[:section.HeaderSize]))
	require.Equal(t, format.TypeDelta, header.Flag.TimestampEncoding())
	require.Equal(t, format.TypeGorilla, header.Flag.ValueEncoding())
	require.Equal(t, format.CompressionNone, header.Flag.TimestampCompression())
	require.Equal(t, format.CompressionNone, header.Flag.ValueCompression())
	require.True(t, header.Flag.IsLittleEndian())
}

// TestNumericEncoder_MaxDataPointsFitsWorstCase pins that a V1 metric holding
// exactly MaxDataPoints() worst-case points still fits the uint16 offset deltas,
// so a following metric does not fail with ErrOffsetOutOfRange.
func TestNumericEncoder_MaxDataPointsFitsWorstCase(t *testing.T) {
	combos := []struct {
		ts, val format.EncodingType
	}{
		{format.TypeDelta, format.TypeGorilla},
		{format.TypeDelta, format.TypeChimp},
		{format.TypeDelta, format.TypeRaw},
		{format.TypeDeltaPacked, format.TypeGorilla},
		{format.TypeDeltaPacked, format.TypeRaw},
		{format.TypeRaw, format.TypeGorilla},
	}

	for _, c := range combos {
		t.Run(fmt.Sprintf("%v-%v", c.ts, c.val), func(t *testing.T) {
			enc, err := NewNumericEncoder(time.Unix(0, 0).UTC(), WithTimestampEncoding(c.ts), WithValueEncoding(c.val))
			require.NoError(t, err)
			n := enc.MaxDataPoints()

			// Alternating huge jumps give delta-of-deltas near ±2^62 (10-byte
			// varints, widest DeltaPacked lanes); pseudo-random bit patterns give
			// the widest XOR blocks.
			timestamps := make([]int64, n)
			values := make([]float64, n)
			state := uint64(0x9E3779B97F4A7C15)
			for i := range n {
				if i%2 == 1 {
					timestamps[i] = 1 << 61
				}
				state ^= state << 13
				state ^= state >> 7
				state ^= state << 17
				values[i] = math.Float64frombits(state&^(0x7FF<<52) | 0x3FF<<52)
			}

			for id := uint64(1); id <= 2; id++ {
				require.NoError(t, enc.StartMetricID(id, n))
				require.NoError(t, enc.AddDataPoints(timestamps, values, nil))
				require.NoError(t, enc.EndMetric(), "metric %d", id)
			}
			_, err = enc.Finish()
			require.NoError(t, err)
		})
	}
}

// TestNumericEncoder_EndMetricCountMismatchIsRetryable pins that EndMetric
// rejecting a short metric leaves codec state untouched, so adding the missing
// points and calling EndMetric again encodes the metric correctly.
func TestNumericEncoder_EndMetricCountMismatchIsRetryable(t *testing.T) {
	combos := []struct{ ts, val format.EncodingType }{
		{format.TypeDeltaPacked, format.TypeRaw},
		{format.TypeDeltaPacked, format.TypeGorilla},
		{format.TypeDelta, format.TypeALP},
		{format.TypeRaw, format.TypeALP},
		{format.TypeDeltaPacked, format.TypeALPRLE},
		{format.TypeDelta, format.TypeGorilla},
		{format.TypeDelta, format.TypeChimp},
	}

	for _, c := range combos {
		t.Run(fmt.Sprintf("%v-%v", c.ts, c.val), func(t *testing.T) {
			const n = 9
			timestamps := make([]int64, n)
			values := make([]float64, n)
			for i := range n {
				timestamps[i] = 5000 + int64(i*i)*7
				values[i] = float64(i)*1.37 + 0.1
			}

			enc, err := NewNumericEncoder(time.Unix(0, 0).UTC(), WithTimestampEncoding(c.ts), WithValueEncoding(c.val))
			require.NoError(t, err)
			require.NoError(t, enc.StartMetricID(1, n))
			require.NoError(t, enc.AddDataPoints(timestamps[:5], values[:5], nil))
			require.ErrorIs(t, enc.EndMetric(), errs.ErrDataPointCountMismatch)
			require.NoError(t, enc.AddDataPoints(timestamps[5:], values[5:], nil))
			require.NoError(t, enc.EndMetric())
			data, err := enc.Finish()
			require.NoError(t, err)

			decoder, err := NewNumericDecoder(data)
			require.NoError(t, err)
			blob, err := decoder.Decode()
			require.NoError(t, err)

			var gotTs []int64
			var gotVals []float64
			for _, dp := range blob.All(1) {
				gotTs = append(gotTs, dp.Ts)
				gotVals = append(gotVals, dp.Val)
			}
			require.Equal(t, timestamps, gotTs)
			require.Equal(t, values, gotVals)
		})
	}
}

// zeroHashMetricName is an 8-byte name whose xxHash64 metric ID is 0, the
// encoders' "no metric open" sentinel.
const zeroHashMetricName = "s\x85\x80}\x8f\vS9"

// TestNumericEncoder_RejectsAtomically pins that rejected StartMetric* and
// AddDataPoints calls leave the encoder unchanged.
func TestNumericEncoder_RejectsAtomically(t *testing.T) {
	require.Equal(t, uint64(0), hash.ID(zeroHashMetricName))

	t.Run("zero-hash metric name is rejected", func(t *testing.T) {
		enc, err := NewNumericEncoder(time.Unix(0, 0).UTC())
		require.NoError(t, err)
		require.ErrorIs(t, enc.StartMetricName(zeroHashMetricName, 1), errs.ErrInvalidMetricName)
		require.NoError(t, enc.StartMetricName("other", 1))
	})

	t.Run("rejected StartMetricID does not lock ID mode", func(t *testing.T) {
		enc, err := NewNumericEncoder(time.Unix(0, 0).UTC())
		require.NoError(t, err)
		require.ErrorIs(t, enc.StartMetricID(0, 5), errs.ErrInvalidMetricID)
		require.NoError(t, enc.StartMetricName("cpu", 1))
	})

	t.Run("AddDataPoints rejects mismatched empty timestamps", func(t *testing.T) {
		enc, err := NewNumericEncoder(time.Unix(0, 0).UTC())
		require.NoError(t, err)
		require.NoError(t, enc.StartMetricID(1, 1))
		require.Error(t, enc.AddDataPoints(nil, []float64{1}, nil))
		require.NoError(t, enc.AddDataPoints(nil, nil, nil))
	})
}

// TestNumericEncoder_FinishStateErrorIsRecoverable pins that Finish rejecting an
// unended metric or an empty encoder leaves the encoder usable, so following
// the error (EndMetric, or adding a metric) and calling Finish again works.
func TestNumericEncoder_FinishStateErrorIsRecoverable(t *testing.T) {
	enc, err := NewNumericEncoder(time.Unix(0, 0).UTC())
	require.NoError(t, err)

	_, err = enc.Finish()
	require.ErrorIs(t, err, errs.ErrNoMetricsAdded)

	require.NoError(t, enc.StartMetricID(1, 2))
	require.NoError(t, enc.AddDataPoint(1000, 1, ""))
	_, err = enc.Finish()
	require.ErrorIs(t, err, errs.ErrMetricNotEnded)

	require.NoError(t, enc.AddDataPoint(2000, 2, ""))
	require.NoError(t, enc.EndMetric())
	data, err := enc.Finish()
	require.NoError(t, err)

	decoder, err := NewNumericDecoder(data)
	require.NoError(t, err)
	blob, err := decoder.Decode()
	require.NoError(t, err)
	require.Equal(t, 2, blob.Len(1))
}

// TestAddFromRows_RejectsWholeCallWhenTooMany pins that a row helper call
// exceeding the open metric's remaining capacity adds no rows, so the caller
// can retry with the correct rows.
func TestAddFromRows_RejectsWholeCallWhenTooMany(t *testing.T) {
	type row struct {
		ts  int64
		val float64
	}
	rows := make([]row, 514)
	for i := range rows {
		rows[i] = row{ts: int64(i), val: float64(i)}
	}
	noTag := func(r row) (int64, float64) { return r.ts, r.val }
	withTag := func(r row) (int64, float64, string) { return r.ts, r.val, "" }

	for name, add := range map[string]func(*NumericEncoder, []row) error{
		"AddFromRowsNoTag": func(e *NumericEncoder, rs []row) error { return AddFromRowsNoTag(e, rs, noTag) },
		"AddFromRows":      func(e *NumericEncoder, rs []row) error { return AddFromRows(e, rs, withTag) },
	} {
		t.Run(name, func(t *testing.T) {
			enc, err := NewNumericEncoder(time.Unix(0, 0).UTC())
			require.NoError(t, err)
			require.NoError(t, enc.StartMetricID(1, 513))
			require.ErrorIs(t, add(enc, rows), errs.ErrTooManyDataPoints)
			require.NoError(t, add(enc, rows[:513]))
			require.NoError(t, enc.EndMetric())
		})
	}
}

// TestAddFromRows_RejectsRowCountOverflowingCapacityCheck pins that a row count
// near math.MaxInt cannot wrap the capacity check and get partly added.
// Zero-size rows make such a slice free to allocate.
func TestAddFromRows_RejectsRowCountOverflowingCapacityCheck(t *testing.T) {
	huge := make([]struct{}, math.MaxInt)
	noTag := func(struct{}) (int64, float64) { return 0, 0 }
	withTag := func(struct{}) (int64, float64, string) { return 0, 0, "" }

	for name, add := range map[string]func(*NumericEncoder, []struct{}) error{
		"AddFromRowsNoTag": func(e *NumericEncoder, rs []struct{}) error { return AddFromRowsNoTag(e, rs, noTag) },
		"AddFromRows":      func(e *NumericEncoder, rs []struct{}) error { return AddFromRows(e, rs, withTag) },
	} {
		t.Run(name, func(t *testing.T) {
			enc, err := NewNumericEncoder(time.Unix(0, 0).UTC())
			require.NoError(t, err)
			require.NoError(t, enc.StartMetricID(1, 513))
			require.NoError(t, add(enc, huge[:1]))
			require.ErrorIs(t, add(enc, huge), errs.ErrTooManyDataPoints)
			// The rejected call added nothing, so the remaining 512 points still fit.
			require.NoError(t, add(enc, huge[:512]))
			require.NoError(t, enc.EndMetric())
		})
	}
}

// referenceSortEntriesByMetricID is sortEntriesByMetricID as it was
// while it sorted a permutation of the entries with a stable sort keyed on the MetricID alone.
// It changes entries and names in place, as the method changes the encoder's, and returns the three payloads.
func referenceSortEntriesByMetricID(
	entries []section.NumericIndexEntry, names []string, rawTs, rawVal, rawTag []byte,
) (sortedTs, sortedVal, sortedTag []byte) {
	n := len(entries)
	if n <= 1 {
		return rawTs, rawVal, rawTag
	}

	type absEntry struct {
		tsOff, valOff, tagOff int
		tsLen, valLen, tagLen int
	}

	abs := make([]absEntry, n)
	var tsAcc, valAcc, tagAcc int
	for i := range n {
		tsAcc += entries[i].TimestampOffset
		valAcc += entries[i].ValueOffset
		tagAcc += entries[i].TagOffset
		abs[i].tsOff = tsAcc
		abs[i].valOff = valAcc
		abs[i].tagOff = tagAcc
	}

	for i := range n {
		if i < n-1 {
			abs[i].tsLen = abs[i+1].tsOff - abs[i].tsOff
			abs[i].valLen = abs[i+1].valOff - abs[i].valOff
			abs[i].tagLen = abs[i+1].tagOff - abs[i].tagOff
		} else {
			abs[i].tsLen = len(rawTs) - abs[i].tsOff
			abs[i].valLen = len(rawVal) - abs[i].valOff
			if len(rawTag) > 0 {
				abs[i].tagLen = len(rawTag) - abs[i].tagOff
			}
		}
	}

	perm := make([]int, n)
	for i := range n {
		perm[i] = i
	}
	slices.SortStableFunc(perm, func(a, b int) int {
		return cmp.Compare(entries[a].MetricID, entries[b].MetricID)
	})

	sortedEntries := make([]section.NumericIndexEntry, n)
	sortedAbs := make([]absEntry, n)
	for i, orig := range perm {
		sortedEntries[i] = entries[orig]
		sortedAbs[i] = abs[orig]
	}

	if len(names) > 0 {
		sortedNames := make([]string, n)
		for i, orig := range perm {
			sortedNames[i] = names[orig]
		}
		copy(names, sortedNames)
	}

	newTs := make([]byte, len(rawTs))
	newVal := make([]byte, len(rawVal))
	var newTag []byte
	if len(rawTag) > 0 {
		newTag = make([]byte, len(rawTag))
	}

	var tsPos, valPos, tagPos int
	for i := range n {
		copy(newTs[tsPos:], rawTs[sortedAbs[i].tsOff:sortedAbs[i].tsOff+sortedAbs[i].tsLen])
		copy(newVal[valPos:], rawVal[sortedAbs[i].valOff:sortedAbs[i].valOff+sortedAbs[i].valLen])
		if len(rawTag) > 0 {
			copy(newTag[tagPos:], rawTag[sortedAbs[i].tagOff:sortedAbs[i].tagOff+sortedAbs[i].tagLen])
		}

		tsPos += sortedAbs[i].tsLen
		valPos += sortedAbs[i].valLen
		tagPos += sortedAbs[i].tagLen
	}

	for i := range n {
		if i == 0 {
			sortedEntries[i].TimestampOffset = 0
			sortedEntries[i].ValueOffset = 0
			sortedEntries[i].TagOffset = 0
		} else {
			sortedEntries[i].TimestampOffset = sortedAbs[i-1].tsLen
			sortedEntries[i].ValueOffset = sortedAbs[i-1].valLen
			sortedEntries[i].TagOffset = sortedAbs[i-1].tagLen
		}
	}

	copy(entries, sortedEntries)

	return newTs, newVal, newTag
}

// sortFixtureTags says what a sort fixture does with tags.
type sortFixtureTags int

const (
	sortFixtureNoTags      sortFixtureTags = iota // no tag bytes, and no entry counts any
	sortFixtureTagged                             // every entry has its tag bytes in the tag payload
	sortFixtureTagsDropped                        // the entries count tag bytes and the tag payload is empty
)

// sortFixture is a set of index entries in the order an encoder would have added them, with the payloads they describe.
type sortFixture struct {
	entries               []section.NumericIndexEntry
	names                 []string
	rawTs, rawVal, rawTag []byte
}

// newSortFixture builds n entries: entry i has the MetricID id gives it, a name that tells its position,
// and segments of random length and content.
func newSortFixture(rng *rand.Rand, n int, id func(i, n int, rng *rand.Rand) uint64, withNames bool, tags sortFixtureTags) sortFixture {
	segment := func(payload []byte, length int) []byte {
		for range length {
			payload = append(payload, byte(rng.Intn(256)))
		}

		return payload
	}
	f := sortFixture{entries: make([]section.NumericIndexEntry, n)}
	if withNames {
		f.names = make([]string, 0, n)
	}
	var prevTs, prevVal, prevTag int
	for i := range n {
		f.entries[i] = section.NewNumericIndexEntry(id(i, n, rng), 1+rng.Intn(50))
		f.entries[i].TimestampOffset, f.entries[i].ValueOffset = prevTs, prevVal
		prevTs, prevVal = 1+rng.Intn(9), 1+rng.Intn(17)
		f.rawTs, f.rawVal = segment(f.rawTs, prevTs), segment(f.rawVal, prevVal)
		if tags != sortFixtureNoTags {
			f.entries[i].TagOffset = prevTag
			prevTag = rng.Intn(4)
			if tags == sortFixtureTagged {
				f.rawTag = segment(f.rawTag, prevTag)
			}
		}
		if withNames {
			f.names = append(f.names, "added."+strconv.Itoa(i))
		}
	}

	return f
}

// TestNumericEncoder_SortEntriesByMetricID_MatchesReference holds the sort of the V2 layout to the reference:
// the same entries with the same offsets, the same names and the same three payloads,
// for entries that share a MetricID as well, which must stay in the order they were added in.
func TestNumericEncoder_SortEntriesByMetricID_MatchesReference(t *testing.T) {
	ids := []struct {
		name string
		id   func(i, n int, rng *rand.Rand) uint64
	}{
		{"distinct IDs in random order", func(_, _ int, rng *rand.Rand) uint64 { return rng.Uint64() | 1 }},
		{"about four entries per ID", func(_, n int, rng *rand.Rand) uint64 { return uint64(rng.Intn(n/4+1)) + 1 }},
		{"two IDs", func(_, _ int, rng *rand.Rand) uint64 { return uint64(rng.Intn(2)) + 1 }},
		{"one ID", func(int, int, *rand.Rand) uint64 { return 7 }},
		{"ascending IDs", func(i, _ int, _ *rand.Rand) uint64 { return uint64(i) + 1 }},
		{"descending IDs", func(i, n int, _ *rand.Rand) uint64 { return uint64(n - i) }},
		{"ascending runs of one ID", func(i, _ int, _ *rand.Rand) uint64 { return uint64(i/3) + 1 }},
	}
	payloads := []struct {
		name      string
		withNames bool
		tags      sortFixtureTags
	}{
		{"IDs only", false, sortFixtureNoTags},
		{"names", true, sortFixtureNoTags},
		{"names and tags", true, sortFixtureTagged},
		{"tags", false, sortFixtureTagged},
		{"names, tag payload dropped", true, sortFixtureTagsDropped},
	}
	for _, idCase := range ids {
		for _, payload := range payloads {
			t.Run(idCase.name+"/"+payload.name, func(t *testing.T) {
				rng := rand.New(rand.NewSource(20261211))
				for _, n := range []int{0, 1, 2, 3, 12, 13, 50, 257, 1000} {
					f := newSortFixture(rng, n, idCase.id, payload.withNames, payload.tags)

					wantEntries, wantNames := slices.Clone(f.entries), slices.Clone(f.names)
					wantTs, wantVal, wantTag := referenceSortEntriesByMetricID(wantEntries, wantNames, f.rawTs, f.rawVal, f.rawTag)

					enc := createTestEncoder(t)
					enc.indexEntries, enc.metricNames = slices.Clone(f.entries), slices.Clone(f.names)
					gotTs, gotVal, gotTag := enc.sortEntriesByMetricID(f.rawTs, f.rawVal, f.rawTag)

					require.Equal(t, wantEntries, enc.indexEntries, "entries, n=%d", n)
					require.Equal(t, wantNames, enc.metricNames, "names, n=%d", n)
					require.Equal(t, wantTs, gotTs, "timestamp payload, n=%d", n)
					require.Equal(t, wantVal, gotVal, "value payload, n=%d", n)
					require.Equal(t, wantTag, gotTag, "tag payload, n=%d", n)
				}
			})
		}
	}
}

// chimpKernelValues returns n values that take every Chimp form:
// repeats, two-decimal steps, integer steps and full-precision steps, chosen at random.
func chimpKernelValues(rng *rand.Rand, n int) []float64 {
	vals := make([]float64, n)
	cur := 100 + rng.Float64()*100
	for i := range vals {
		switch rng.Intn(4) {
		case 0: // the previous value again
		case 1:
			cur = math.Round((cur+rng.Float64()-0.5)*100) / 100
		case 2:
			cur = math.Floor(cur) + float64(rng.Intn(10)+1)
		default:
			cur += cur * (rng.Float64()*2 - 1) * 0.005
		}
		vals[i] = cur
	}

	return vals
}

// chimpKernelBlobs encodes a fixed list of blobs with Chimp values and returns each by name.
// The list: IDs and names; with and without shared timestamps
// (a blob with them repeats some sizes, so metrics of one size share their timestamp column);
// AddDataPoint and AddDataPoints mixed; metrics of 1 to 200 points;
// a metric ended with too few points and retried; a rejected point; Finish called with a metric open;
// and the blobs ExtractMetric writes from one of them.
func chimpKernelBlobs(t *testing.T) map[string][]byte {
	t.Helper()
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	sizes := []int{1, 2, 3, 4, 5, 9, 30, 63, 64, 65, 66, 129, 200}
	blobs := map[string][]byte{}

	// encode writes one blob: a metric per size, ID or name, its points one at a time or mixed with slices.
	// With shared timestamps it adds metrics of sizes already written, whose timestamp columns are the same.
	encode := func(name string, seed int64, names, mixed, shared bool) {
		rng := rand.New(rand.NewSource(seed))
		opts := []NumericEncoderOption{WithTimestampEncoding(format.TypeDeltaPacked), WithValueEncoding(format.TypeChimp)}
		metrics := sizes
		if shared {
			opts = append(opts, WithSharedTimestamps())
			metrics = append(slices.Clone(sizes), 9, 30, 30, 200)
		}
		enc, err := NewNumericEncoder(start, opts...)
		require.NoError(t, err, name)
		for m, n := range metrics {
			if names {
				require.NoError(t, enc.StartMetricName(fmt.Sprintf("metric.%d", m), n), name)
			} else {
				require.NoError(t, enc.StartMetricID(uint64(m)+1, n), name)
			}
			ts := make([]int64, n)
			for i := range ts {
				ts[i] = start.UnixMicro() + int64(i)*1_000_000
			}
			vals := chimpKernelValues(rng, n)
			for i := 0; i < n; {
				if k := 1 + rng.Intn(9); mixed && rng.Intn(3) == 0 {
					k = min(k, n-i)
					require.NoError(t, enc.AddDataPoints(ts[i:i+k], vals[i:i+k], nil), name)
					i += k

					continue
				}
				require.NoError(t, enc.AddDataPoint(ts[i], vals[i], ""), name)
				i++
			}
			require.NoError(t, enc.EndMetric(), name)
		}
		data, err := enc.Finish()
		require.NoError(t, err, name)
		blobs[name] = data
	}
	encode("ids", 1, false, false, false)
	encode("names", 2, true, false, false)
	encode("ids, shared timestamps", 3, false, false, true)
	encode("names, shared timestamps", 4, true, false, true)
	encode("ids, points and slices", 5, false, true, false)
	encode("names, points and slices, shared timestamps", 6, true, true, true)

	// The calls the encoder refuses, each followed by what makes the blob valid.
	rng := rand.New(rand.NewSource(7))
	enc, err := NewNumericEncoder(start, WithTimestampEncoding(format.TypeDeltaPacked), WithValueEncoding(format.TypeChimp))
	require.NoError(t, err)
	vals := chimpKernelValues(rng, 3*70)
	require.NoError(t, enc.StartMetricID(1, 70))
	for i, v := range vals[:69] {
		require.NoError(t, enc.AddDataPoint(int64(i), v, ""))
	}
	require.ErrorIs(t, enc.EndMetric(), errs.ErrDataPointCountMismatch, "a metric ended with too few points")
	require.NoError(t, enc.AddDataPoint(69, vals[69], ""))
	require.NoError(t, enc.EndMetric(), "the same metric, retried")
	require.NoError(t, enc.StartMetricID(2, 70))
	for i, v := range vals[70:140] {
		require.NoError(t, enc.AddDataPoint(int64(i), v, ""))
	}
	require.ErrorIs(t, enc.AddDataPoint(70, vals[140], ""), errs.ErrTooManyDataPoints, "a point past the claimed count")
	require.NoError(t, enc.EndMetric())
	require.NoError(t, enc.StartMetricID(3, 70))
	for i, v := range vals[140:] {
		require.NoError(t, enc.AddDataPoint(int64(i), v, ""))
	}
	_, err = enc.Finish()
	require.ErrorIs(t, err, errs.ErrMetricNotEnded, "Finish with a metric open")
	require.NoError(t, enc.EndMetric())
	blobs["refused calls"], err = enc.Finish()
	require.NoError(t, err)

	// ExtractMetric splits a metric into blobs of 7 points, which it writes through the encoder.
	dec, err := NewNumericDecoder(blobs["names"])
	require.NoError(t, err)
	src, err := dec.Decode()
	require.NoError(t, err)
	out, err := src.ExtractMetric(hash.ID("metric.12"), 7)
	require.NoError(t, err)
	require.Len(t, out, 200/7+1)
	for i, b := range out {
		blobs[fmt.Sprintf("ExtractMetric, blob %d", i)] = b
	}

	for name, data := range blobs {
		dec, err := NewNumericDecoder(data)
		require.NoError(t, err, name)
		b, err := dec.Decode()
		require.NoError(t, err, name)
		require.Equal(t, format.TypeChimp, b.ValueEncoding(), "%s: value encoding", name)
		require.Equal(t, strings.Contains(name, "shared timestamps"), dec.header.Flag.HasSharedTimestamps(),
			"%s: the shared timestamp table", name)
	}

	return blobs
}

// TestNumericEncoder_ChimpKernelBytes requires the blobs of chimpKernelBlobs to be the same bytes
// with the Chimp encode kernel and without it.
// It runs itself as a child process with GODEBUG=cpu.bmi2=off, which turns the kernel off,
// and compares the child's digest of each blob with its own.
// The child fails unless the CPU features it sees lack BMI2.
// Without the kernel at start the parent skips; with MEBO_REQUIRE_CHIMP_ENCODE_KERNEL set it fails instead.
func TestNumericEncoder_ChimpKernelBytes(t *testing.T) {
	const prefix = "chimp-kernel-digest\t"
	digests := map[string]string{}
	for name, data := range chimpKernelBlobs(t) {
		digests[name] = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	if os.Getenv("MEBO_CHIMP_ENCODE_CHILD") != "" {
		require.False(t, arch.X86HasBMI2(), "arch.X86HasBMI2 under GODEBUG=%s", os.Getenv("GODEBUG"))
		for name, sum := range digests {
			fmt.Printf("%s%s\t%s\n", prefix, name, sum)
		}

		return
	}
	if !arch.X86HasBMI2() {
		if os.Getenv("MEBO_REQUIRE_CHIMP_ENCODE_KERNEL") != "" {
			t.Fatal("MEBO_REQUIRE_CHIMP_ENCODE_KERNEL is set, and the process started without the Chimp encode kernel")
		}
		t.Skip("the CPU lacks BMI1 or BMI2, or GODEBUG masks one: no Chimp encode kernel to compare")
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestNumericEncoder_ChimpKernelBytes$", "-test.count=1")
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GODEBUG=") || strings.HasPrefix(kv, "MEBO_REQUIRE_CHIMP_ENCODE_KERNEL=")
	})
	cmd.Env = append(cmd.Env, "MEBO_CHIMP_ENCODE_CHILD=1", "GODEBUG=cpu.bmi2=off")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "child process with GODEBUG=cpu.bmi2=off:\n%s", out)
	child := map[string]string{}
	for sc := bufio.NewScanner(bytes.NewReader(out)); sc.Scan(); {
		if line, ok := strings.CutPrefix(sc.Text(), prefix); ok {
			name, sum, _ := strings.Cut(line, "\t")
			child[name] = sum
		}
	}
	require.Equal(t, digests, child, "digests with the kernel, and from the child without it")
	t.Logf("%d blobs, the same bytes with the Chimp encode kernel and without it", len(digests))
}

// TestNumericEncoder_ChimpDirect requires, for each value encoding,
// that the encoder holds its value encoder by type exactly when the values are Chimp,
// and that it is then the object valEncoder holds, so that every method sees the same encoder.
func TestNumericEncoder_ChimpDirect(t *testing.T) {
	for _, enc := range []format.EncodingType{format.TypeRaw, format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE} {
		e, err := NewNumericEncoder(time.Now(), WithValueEncoding(enc))
		require.NoError(t, err, enc.String())
		if enc != format.TypeChimp {
			require.Nil(t, e.chimpEnc, "%s: the Chimp encoder by type", enc)
			continue
		}
		require.NotNil(t, e.chimpEnc, "%s: the Chimp encoder by type", enc)
		require.Same(t, e.chimpEnc, e.valEncoder, "%s: the Chimp encoder by type and valEncoder", enc)
	}
}
