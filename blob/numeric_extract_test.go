package blob

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/errs"
	"github.com/arloliu/mebo/format"
	"github.com/arloliu/mebo/internal/hash"
	"github.com/arloliu/mebo/section"
)

// extractPoint is one point as an extraction must give it back: the value is compared as bits.
type extractPoint struct {
	ts   int64
	bits uint64
	tag  string
}

// extractRead resolves the extracted metric in a set built from the output.
type extractRead func(bs BlobSet) (NumericMetric, bool)

// extractTestMember is one member of an extraction test set: the metrics it holds and its encoder options.
type extractTestMember struct {
	metrics []handleTestMetric
	names   bool
	opts    []NumericEncoderOption
}

func extractReadID(id uint64) extractRead {
	return func(bs BlobSet) (NumericMetric, bool) { return bs.NumericMetric(id) }
}

func extractReadName(name string) extractRead {
	return func(bs BlobSet) (NumericMetric, bool) { return bs.NumericMetricByName(name) }
}

// extractPoints reads every point the handle has.
func extractPoints(h *NumericMetric) []extractPoint {
	points := make([]extractPoint, 0, h.Len())
	h.ForEach(func(_ int, dp NumericDataPoint) bool {
		points = append(points, extractPoint{ts: dp.Ts, bits: math.Float64bits(dp.Val), tag: dp.Tag})

		return true
	})

	return points
}

// extractSourcePoints reads the metric from the source set, which must hold it.
func extractSourcePoints(t *testing.T, bs BlobSet, read extractRead) []extractPoint {
	t.Helper()
	h, ok := read(bs)
	require.True(t, ok, "the source must hold the metric")

	return extractPoints(&h)
}

func extractDecode(tb testing.TB, data []byte) NumericBlob {
	tb.Helper()
	dec, err := NewNumericDecoder(data)
	require.NoError(tb, err)
	blob, err := dec.Decode()
	require.NoError(tb, err)

	return blob
}

func extractHeader(t *testing.T, data []byte) section.NumericHeader {
	t.Helper()
	header, err := section.ParseNumericHeader(data[:section.HeaderSize])
	require.NoError(t, err)

	return header
}

// extractTestSet builds a set of the members, each an hour after the one before.
func extractTestSet(tb testing.TB, members []extractTestMember) BlobSet {
	tb.Helper()
	blobs := make([]NumericBlob, len(members))
	for k, m := range members {
		blobs[k] = handleTestBlobAt(tb, handleTestStart+int64(k)*3_600_000_000, m.metrics, m.names, m.opts...)
	}

	return NewBlobSet(blobs, nil)
}

// extractTestMetric returns points points of one metric for member k of a set, later than those of the member before.
func extractTestMetric(id uint64, name string, k, points int) handleTestMetric {
	ts, vals, tags := handleTestSeries(points, int64(k)*int64(points)*15_000_000, float64(id%7)*10+float64(k))

	return handleTestMetric{id: id, name: name, ts: ts, vals: vals, tags: tags}
}

// requireExtractReadsBack checks the first rule of an extraction: every output blob is complete and holds one metric,
// their start times strictly increase, and a set built from them in the order returned or reversed,
// from the encoded blobs or from decoded ones, reads the points want.
// It returns the decoded output blobs in the order returned.
func requireExtractReadsBack(t *testing.T, out [][]byte, want []extractPoint, read extractRead) []NumericBlob {
	t.Helper()
	require.NotEmpty(t, out)

	blobs := make([]NumericBlob, len(out))
	total := 0
	for i, data := range out {
		require.NoError(t, Verify(data), "output blob %d", i)
		blobs[i] = extractDecode(t, data)
		require.Equal(t, 1, blobs[i].MetricCount(), "output blob %d", i)
		total += blobs[i].index.sorted[0].Count
		if i > 0 {
			require.Greater(t, blobs[i].startTimeMicros, blobs[i-1].startTimeMicros, "start time of output blob %d", i)
		}
	}
	require.Equal(t, len(want), total, "points in the output")

	reversedData := slices.Clone(out)
	slices.Reverse(reversedData)
	reversedBlobs := slices.Clone(blobs)
	slices.Reverse(reversedBlobs)

	decodedSet := func(data [][]byte) BlobSet {
		bs, err := DecodeBlobSet(data...)
		require.NoError(t, err)

		return bs
	}
	for name, bs := range map[string]BlobSet{
		"DecodeBlobSet as returned": decodedSet(out),
		"DecodeBlobSet reversed":    decodedSet(reversedData),
		"NewBlobSet as returned":    NewBlobSet(blobs, nil),
		"NewBlobSet reversed":       NewBlobSet(reversedBlobs, nil),
	} {
		h, ok := read(bs)
		require.True(t, ok, "%s: the output must hold the metric", name)
		require.Equal(t, want, extractPoints(&h), name)
	}

	return blobs
}

// TestExtractNumeric_SeedBlobs runs every mode over every decoder fuzz seed.
// Between them the seeds hold every pairing of timestamp and value encoding, both byte orders and layouts,
// tags, names, shared timestamps, payload compression and the ALP and DeltaPacked widths.
func TestExtractNumeric_SeedBlobs(t *testing.T) {
	for i, data := range numericFuzzSeeds(t) {
		blob := extractDecode(t, data)
		bs := NewBlobSet([]NumericBlob{blob}, nil)
		ids := blob.MetricIDs()
		names := blob.MetricNames()

		for _, m := range []int{0, len(ids) / 2, len(ids) - 1} {
			want := extractSourcePoints(t, bs, extractReadID(ids[m]))
			for _, pointsPerBlob := range []int{5, ExtractPerSourceBlob, ExtractSingleBlob} {
				out, err := blob.ExtractMetric(ids[m], pointsPerBlob)
				require.NoError(t, err, "seed %d metric %d mode %d", i, m, pointsPerBlob)
				decoded := requireExtractReadsBack(t, out, want, extractReadID(ids[m]))

				for _, o := range decoded {
					require.Equal(t, blob.tsEncType, o.tsEncType, "seed %d", i)
					require.Equal(t, blob.valEncType, o.valEncType, "seed %d", i)
					require.Equal(t, blob.IsBigEndian(), o.IsBigEndian(), "seed %d", i)
					require.Equal(t, blob.IsV2Layout(), o.IsV2Layout(), "seed %d", i)
					require.Equal(t, blob.compression, o.compression, "seed %d", i)
					require.Equal(t, blob.HasMetricNames(), o.HasMetricNames(), "seed %d", i)
					require.Nil(t, o.sharedTs, "seed %d: one metric shares nothing", i)
				}

				if len(names) > 0 {
					out, err = blob.ExtractMetricByName(names[m], pointsPerBlob)
					require.NoError(t, err, "seed %d metric %q mode %d", i, names[m], pointsPerBlob)
					decoded = requireExtractReadsBack(t, out, want, extractReadName(names[m]))
					require.Equal(t, []string{names[m]}, decoded[0].MetricNames())
				}
			}
		}
	}
}

func TestExtractNumeric_SetModes(t *testing.T) {
	// handleTestSet: four members of 20 points; "all" is in each, "some" in the second and fourth, "one" in the third.
	modes := []struct {
		pointsPerBlob int
		sizes         map[string][]int
	}{
		{7, map[string][]int{"all": {7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 3}, "some": {7, 7, 7, 7, 7, 5}, "one": {7, 7, 6}}},
		{1, nil},
		{20, map[string][]int{"all": {20, 20, 20, 20}, "some": {20, 20}, "one": {20}}},
		{30, map[string][]int{"all": {30, 30, 20}, "some": {30, 10}, "one": {20}}},
		{80, map[string][]int{"all": {80}, "some": {40}, "one": {20}}},
		{math.MaxInt, map[string][]int{"all": {80}, "some": {40}, "one": {20}}},
		{ExtractPerSourceBlob, map[string][]int{"all": {20, 20, 20, 20}, "some": {20, 20}, "one": {20}}},
		{ExtractSingleBlob, map[string][]int{"all": {80}, "some": {40}, "one": {20}}},
	}

	for _, names := range []bool{false, true} {
		bs, _ := handleTestSet(t, handleTestSetMembers(), names, WithTagsEnabled(true))
		for _, name := range []string{"all", "some", "one"} {
			id := handleTestSetID(name)
			if names {
				id = hash.ID(name)
			}
			want := extractSourcePoints(t, bs, extractReadID(id))

			for _, mode := range modes {
				t.Run(fmt.Sprintf("names=%t/%s/%d", names, name, mode.pointsPerBlob), func(t *testing.T) {
					out, err := bs.ExtractNumericMetric(id, mode.pointsPerBlob)
					require.NoError(t, err)
					decoded := requireExtractReadsBack(t, out, want, extractReadID(id))

					if mode.sizes != nil {
						sizes := make([]int, len(decoded))
						for i, o := range decoded {
							sizes[i] = o.index.sorted[0].Count
						}
						require.Equal(t, mode.sizes[name], sizes)
					} else {
						require.Len(t, out, len(want))
					}
					require.Equal(t, want[0].ts, decoded[0].startTimeMicros, "a blob starts at its first point")

					if !names {
						return
					}
					byName, err := bs.ExtractNumericMetricByName(name, mode.pointsPerBlob)
					require.NoError(t, err)
					require.Equal(t, out, byName, "by name and by ID give the same blobs")
				})
			}
		}
	}
}

func TestExtractNumeric_ValueBits(t *testing.T) {
	special := []float64{
		0, math.Copysign(0, -1), math.Inf(1), math.Inf(-1),
		math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64, math.MaxFloat64, 0x1p-1050,
		math.NaN(), math.Float64frombits(0x7ff8000000000001), math.Float64frombits(0xfff0000000000abc),
		math.Float64frombits(0x7ff4000000000000), 1.5, 1.5, -2.25,
	}
	shapes := map[string]func(i int) float64{
		// Two decimals with a value no decimal exponent restores now and then.
		"decimals with exceptions": func(i int) float64 {
			if i%17 == 5 {
				return math.Pi * float64(i)
			}

			return math.Round(float64(i)*12.37) / 100
		},
		"full precision": func(i int) float64 { return math.Sqrt(float64(i)+2) * 1e3 },
		"arbitrary bits": func(i int) float64 { return math.Float64frombits(uint64(i+1) * 0x9E3779B97F4A7C15) },
		"long runs":      func(i int) float64 { return float64(i / 40) },
		"special values": func(i int) float64 { return special[i%len(special)] },
	}

	alpSchemes, rleSchemes := map[byte]bool{}, map[byte]bool{}
	for _, valEnc := range []format.EncodingType{format.TypeRaw, format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE} {
		for shape, value := range shapes {
			t.Run(valEnc.String()+"/"+shape, func(t *testing.T) {
				const points = 120
				members := make([]extractTestMember, 2)
				for k := range members {
					m := extractTestMetric(9, "m", k, points)
					for i := range m.vals {
						m.vals[i] = value(k*points + i)
					}
					members[k] = extractTestMember{metrics: []handleTestMetric{m}, opts: []NumericEncoderOption{WithValueEncoding(valEnc)}}
				}
				bs := extractTestSet(t, members)
				for _, b := range bs.numericBlobs {
					scheme := b.valPayload[b.index.sorted[0].ValueOffset]
					if valEnc == format.TypeALP {
						alpSchemes[scheme] = true
					}
					if valEnc == format.TypeALPRLE {
						rleSchemes[scheme] = true
					}
				}

				want := extractSourcePoints(t, bs, extractReadID(9))
				for _, pointsPerBlob := range []int{50, ExtractPerSourceBlob, ExtractSingleBlob} {
					out, err := bs.ExtractNumericMetric(9, pointsPerBlob)
					require.NoError(t, err)
					requireExtractReadsBack(t, out, want, extractReadID(9))
				}
			})
		}
	}

	// The shapes reach every ALP column layout: main, split, raw and, for ALP-RLE, runs.
	require.Equal(t, map[byte]bool{0: true, 1: true, 2: true}, alpSchemes)
	require.Equal(t, map[byte]bool{0: true, 1: true, 2: true, 3: true}, rleSchemes)
}

func TestExtractNumeric_Settings(t *testing.T) {
	other := func(k int) handleTestMetric { return extractTestMetric(2, "other", k, 20) }
	metric := func(k int) handleTestMetric { return extractTestMetric(1, "m", k, 20) }
	bs := extractTestSet(t, []extractTestMember{
		// The first member does not hold the metric, so the second gives the settings.
		{metrics: []handleTestMetric{other(0)}, opts: []NumericEncoderOption{WithValueEncoding(format.TypeRaw)}},
		{metrics: []handleTestMetric{metric(1), other(1)}, opts: []NumericEncoderOption{
			WithTimestampEncoding(format.TypeDeltaPacked), WithValueEncoding(format.TypeALP),
			WithTimestampCompression(format.CompressionS2), WithValueCompression(format.CompressionZstd),
			WithBigEndian(), WithBlobLayoutV2(),
		}},
		{metrics: []handleTestMetric{metric(2)}, opts: []NumericEncoderOption{
			WithTimestampEncoding(format.TypeDelta), WithValueEncoding(format.TypeGorilla),
			WithValueCompression(format.CompressionLZ4),
		}},
	})
	want := extractSourcePoints(t, bs, extractReadID(1))

	type settings struct {
		tsEnc, valEnc   format.EncodingType
		tsComp, valComp format.CompressionType
		bigEndian, v2   bool
	}
	base := settings{
		tsEnc: format.TypeDeltaPacked, valEnc: format.TypeALP,
		tsComp: format.CompressionS2, valComp: format.CompressionZstd, bigEndian: true, v2: true,
	}
	with := func(change func(*settings)) settings {
		s := base
		change(&s)

		return s
	}

	tests := []struct {
		name string
		opts []NumericEncoderOption
		want settings
	}{
		{name: "the source's settings", want: base},
		{
			name: "timestamp encoding", opts: []NumericEncoderOption{WithTimestampEncoding(format.TypeRaw)},
			want: with(func(s *settings) { s.tsEnc = format.TypeRaw }),
		},
		{
			name: "value encoding", opts: []NumericEncoderOption{WithValueEncoding(format.TypeChimp)},
			want: with(func(s *settings) { s.valEnc = format.TypeChimp }),
		},
		{
			name: "timestamp compression", opts: []NumericEncoderOption{WithTimestampCompression(format.CompressionNone)},
			want: with(func(s *settings) { s.tsComp = format.CompressionNone }),
		},
		{
			name: "value compression", opts: []NumericEncoderOption{WithValueCompression(format.CompressionLZ4)},
			want: with(func(s *settings) { s.valComp = format.CompressionLZ4 }),
		},
		{
			name: "byte order", opts: []NumericEncoderOption{WithLittleEndian()},
			want: with(func(s *settings) { s.bigEndian = false }),
		},
		{
			name: "the last setting wins",
			opts: []NumericEncoderOption{WithValueEncoding(format.TypeRaw), WithValueEncoding(format.TypeGorilla)},
			want: with(func(s *settings) { s.valEnc = format.TypeGorilla }),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, pointsPerBlob := range []int{15, ExtractPerSourceBlob, ExtractSingleBlob} {
				out, err := bs.ExtractNumericMetric(1, pointsPerBlob, WithExtractEncoderOptions(tt.opts...))
				require.NoError(t, err)
				requireExtractReadsBack(t, out, want, extractReadID(1))

				for _, data := range out {
					flag := extractHeader(t, data).Flag
					require.Equal(t, tt.want, settings{
						tsEnc: flag.TimestampEncoding(), valEnc: flag.ValueEncoding(),
						tsComp: flag.TimestampCompression(), valComp: flag.ValueCompression(),
						bigEndian: flag.IsBigEndian(), v2: flag.IsV2(),
					})
				}
			}
		})
	}

	t.Run("options given together and apart give the same blobs", func(t *testing.T) {
		together, err := bs.ExtractNumericMetric(1, 15, WithExtractEncoderOptions(
			WithValueEncoding(format.TypeRaw), WithLittleEndian(), WithValueEncoding(format.TypeChimp)))
		require.NoError(t, err)
		apart, err := bs.ExtractNumericMetric(1, 15,
			WithExtractEncoderOptions(WithValueEncoding(format.TypeRaw)),
			WithExtractEncoderOptions(),
			WithExtractTextEncoderOptions(),
			WithExtractEncoderOptions(WithLittleEndian()),
			WithExtractEncoderOptions(WithValueEncoding(format.TypeChimp)))
		require.NoError(t, err)
		require.Equal(t, together, apart)
		require.Equal(t, format.TypeChimp, extractHeader(t, apart[0]).Flag.ValueEncoding())
	})

	t.Run("every compression type is taken over", func(t *testing.T) {
		types := []format.CompressionType{format.CompressionNone, format.CompressionZstd, format.CompressionS2, format.CompressionLZ4}
		for _, tsComp := range types {
			for _, valComp := range types {
				src := extractTestSet(t, []extractTestMember{{
					metrics: []handleTestMetric{metric(0)},
					opts:    []NumericEncoderOption{WithTimestampCompression(tsComp), WithValueCompression(valComp)},
				}})
				out, err := src.ExtractNumericMetric(1, 8)
				require.NoError(t, err)
				for _, data := range out {
					flag := extractHeader(t, data).Flag
					require.Equal(t, tsComp, flag.TimestampCompression())
					require.Equal(t, valComp, flag.ValueCompression())
				}
			}
		}
	})
}

func TestExtractNumeric_SharedTimestamps(t *testing.T) {
	// Three metrics share their timestamps and the fourth has its own.
	metrics := handleTestMetrics(4, 30, handleTestUniqueLast)
	members := make([]NumericBlob, 2)
	for k := range members {
		shifted := make([]handleTestMetric, len(metrics))
		for m, metric := range metrics {
			shifted[m] = metric
			shifted[m].ts = make([]int64, len(metric.ts))
			for i, ts := range metric.ts {
				shifted[m].ts[i] = ts + int64(k)*3_600_000_000
			}
		}
		members[k] = handleTestBlobAt(t, handleTestStart+int64(k)*3_600_000_000, shifted, false,
			WithSharedTimestamps(), WithTimestampEncoding(format.TypeDeltaPacked))
		require.NotNil(t, members[k].sharedTs, "the source must share timestamps")
	}
	bs := NewBlobSet(members, nil)

	for _, metric := range metrics {
		want := extractSourcePoints(t, bs, extractReadID(metric.id))
		for _, pointsPerBlob := range []int{11, ExtractPerSourceBlob, ExtractSingleBlob} {
			out, err := bs.ExtractNumericMetric(metric.id, pointsPerBlob)
			require.NoError(t, err)
			decoded := requireExtractReadsBack(t, out, want, extractReadID(metric.id))
			for i, o := range decoded {
				require.True(t, o.IsV2Layout())
				require.False(t, extractHeader(t, out[i]).Flag.HasSharedTimestamps())
				require.Nil(t, o.sharedTs)
			}
		}
	}
}

// TestExtractNumeric_SharedGroupOfAnotherLength gives a metric a point count its shared timestamp group does not have,
// which only a malformed blob does: the extraction fails as Verify does, and writes nothing past the metric's points.
func TestExtractNumeric_SharedGroupOfAnotherLength(t *testing.T) {
	for _, count := range []int{29, 31, 1, 60} {
		blob := handleTestBlob(t, handleTestMetrics(3, 30, handleTestIdentical), false,
			WithSharedTimestamps(), WithTimestampEncoding(format.TypeDeltaPacked), WithValueEncoding(format.TypeRaw))
		require.Len(t, blob.sharedTs.lookup(blob.index.sorted[1].TimestampOffset), 30, "the metric must read a shared group")
		blob.index.sorted[1].Count = count
		require.Error(t, blob.verify())

		for _, pointsPerBlob := range []int{7, ExtractSingleBlob} {
			out, err := blob.ExtractMetric(2, pointsPerBlob)
			require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints, "count %d", count)
			require.ErrorContains(t, err, "timestamp column")
			require.Nil(t, out)
		}
	}
}

// TestExtractNumeric_EncodingMatrix crosses the three timestamp encodings with the five value encodings,
// both byte orders, and the three forms a source's index takes: v1, v2 with compact entries and v2 with extended ones.
func TestExtractNumeric_EncodingMatrix(t *testing.T) {
	layouts := []struct {
		name     string
		opts     []NumericEncoderOption
		v2, ext  bool
		filler   int // points of a first metric whose value column pushes the next one's offset past a compact entry
		extracts []int
	}{
		{name: "v1", extracts: []int{17, ExtractPerSourceBlob, ExtractSingleBlob}},
		{name: "v2", opts: []NumericEncoderOption{WithBlobLayoutV2()}, v2: true, extracts: []int{17, ExtractPerSourceBlob, ExtractSingleBlob}},
		{name: "v2 extended", opts: []NumericEncoderOption{WithBlobLayoutV2()}, v2: true, ext: true, filler: 8200, extracts: []int{17, ExtractSingleBlob}},
	}
	byteOrders := map[string]NumericEncoderOption{"little": WithLittleEndian(), "big": WithBigEndian()}

	for _, tsEnc := range []format.EncodingType{format.TypeRaw, format.TypeDelta, format.TypeDeltaPacked} {
		for _, valEnc := range []format.EncodingType{format.TypeRaw, format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE} {
			for order, orderOpt := range byteOrders {
				for _, layout := range layouts {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", tsEnc, valEnc, order, layout.name), func(t *testing.T) {
						opts := append([]NumericEncoderOption{WithTimestampEncoding(tsEnc), WithValueEncoding(valEnc), orderOpt}, layout.opts...)
						encoded := make([][]byte, 2)
						for k := range encoded {
							var metrics []handleTestMetric
							if layout.filler > 0 {
								// IDs sort before the extracted metric's, and no encoding stores these bits in under 8 bytes a point.
								filler := extractTestMetric(1, "", k, layout.filler)
								for i := range filler.vals {
									filler.vals[i] = math.Float64frombits(uint64(i+1) * 0x9E3779B97F4A7C15)
								}
								metrics = append(metrics, filler)
							}
							metrics = append(metrics, extractTestMetric(5, "", k, 40), extractTestMetric(6, "", k, 40))
							encoded[k] = handleTestBlobBytes(t, handleTestStart+int64(k)*3_600_000_000, metrics, false, opts...)

							flag := extractHeader(t, encoded[k]).Flag
							require.Equal(t, layout.v2, flag.IsV2(), "the source's layout")
							require.Equal(t, layout.ext, flag.IsV2Ext(), "the source's index entries")
							require.Equal(t, order == "big", flag.IsBigEndian(), "the source's byte order")
						}
						bs, err := DecodeBlobSet(encoded...)
						require.NoError(t, err)

						for _, id := range []uint64{5, 6} {
							want := extractSourcePoints(t, bs, extractReadID(id))
							for _, pointsPerBlob := range layout.extracts {
								out, err := bs.ExtractNumericMetric(id, pointsPerBlob)
								require.NoError(t, err)
								requireExtractReadsBack(t, out, want, extractReadID(id))
								for _, data := range out {
									flag := extractHeader(t, data).Flag
									require.Equal(t, tsEnc, flag.TimestampEncoding())
									require.Equal(t, valEnc, flag.ValueEncoding())
									require.Equal(t, order == "big", flag.IsBigEndian())
									require.Equal(t, layout.v2, flag.IsV2())
									require.False(t, flag.IsV2Ext(), "80 points at offset zero need no extended entry")
								}
							}
						}
					})
				}
			}
		}
	}
}

func TestExtractNumeric_Tags(t *testing.T) {
	tagsOn := []NumericEncoderOption{WithTagsEnabled(true)}
	// member builds a member holding the metric and one other, whose tags keep the blob tagged when the metric's are empty.
	member := func(k int, tagged, emptyTags bool) extractTestMember {
		m, other := extractTestMetric(1, "m", k, 20), extractTestMetric(2, "other", k, 20)
		if emptyTags {
			m.tags = make([]string, len(m.ts))
		}
		if !tagged {
			return extractTestMember{metrics: []handleTestMetric{m, other}}
		}

		return extractTestMember{metrics: []handleTestMetric{m, other}, opts: tagsOn}
	}
	off := WithExtractEncoderOptions(WithTagsEnabled(false))
	on := WithExtractEncoderOptions(WithTagsEnabled(true))

	tests := []struct {
		name    string
		members []extractTestMember
		tagged  bool // some member has tags, so they cannot be turned off
		outTags bool // some output blob keeps a tag column
	}{
		{name: "every member", members: []extractTestMember{member(0, true, false), member(1, true, false)}, tagged: true, outTags: true},
		{name: "no member", members: []extractTestMember{member(0, false, false), member(1, false, false)}},
		{name: "the base without them", members: []extractTestMember{member(0, false, false), member(1, true, false)}, tagged: true, outTags: true},
		{name: "the base alone", members: []extractTestMember{member(0, true, false), member(1, false, false), member(2, false, false)}, tagged: true, outTags: true},
		{name: "all empty beside a tagged metric", members: []extractTestMember{member(0, true, true), member(1, true, true)}, tagged: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bs := extractTestSet(t, tt.members)
			want := extractSourcePoints(t, bs, extractReadID(1))

			// 30 points make the second output blob span two members.
			for _, pointsPerBlob := range []int{30, 7, ExtractPerSourceBlob, ExtractSingleBlob} {
				for name, opts := range map[string][]ExtractOption{"no option": nil, "off then on": {off, on}, "on": {on}} {
					out, err := bs.ExtractNumericMetric(1, pointsPerBlob, opts...)
					require.NoError(t, err, name)
					decoded := requireExtractReadsBack(t, out, want, extractReadID(1))
					require.Equal(t, tt.outTags, slices.ContainsFunc(decoded, func(o NumericBlob) bool { return o.HasTag() }), name)
				}

				for name, opts := range map[string][]ExtractOption{"off": {off}, "on then off": {on, off}} {
					out, err := bs.ExtractNumericMetric(1, pointsPerBlob, opts...)
					if tt.tagged {
						require.ErrorIs(t, err, errs.ErrInvalidExtractOption, name)
						require.Nil(t, out, name)

						continue
					}
					require.NoError(t, err, name)
					requireExtractReadsBack(t, out, want, extractReadID(1))
				}
			}
		})
	}

	t.Run("an output blob built from untagged members has no tags", func(t *testing.T) {
		bs := extractTestSet(t, []extractTestMember{member(0, false, false), member(1, true, false)})
		out, err := bs.ExtractNumericMetric(1, ExtractPerSourceBlob)
		require.NoError(t, err)
		require.False(t, extractDecode(t, out[0]).HasTag())
		require.True(t, extractDecode(t, out[1]).HasTag())
	})
}

func TestExtractNumeric_Identity(t *testing.T) {
	named := func(k int, name string) extractTestMember {
		return extractTestMember{metrics: []handleTestMetric{extractTestMetric(0, name, k, 20)}, names: true}
	}
	byID := func(k int, id uint64) extractTestMember {
		return extractTestMember{metrics: []handleTestMetric{extractTestMetric(id, "", k, 20)}}
	}
	withNames := WithExtractEncoderOptions(WithMetricNames())
	modes := []int{15, ExtractPerSourceBlob, ExtractSingleBlob}

	// requireNamed checks that every output blob carries the name and, with it, turns the other colliding name away.
	requireNamed := func(t *testing.T, decoded []NumericBlob, name string) {
		t.Helper()
		for i, o := range decoded {
			require.Equal(t, []string{name}, o.MetricNames(), "output blob %d", i)
		}
	}

	t.Run("a source without names", func(t *testing.T) {
		bs := extractTestSet(t, []extractTestMember{byID(0, 77), byID(1, 77)})
		want := extractSourcePoints(t, bs, extractReadID(77))
		for _, mode := range modes {
			out, err := bs.ExtractNumericMetric(77, mode)
			require.NoError(t, err)
			for _, o := range requireExtractReadsBack(t, out, want, extractReadID(77)) {
				require.False(t, o.HasMetricNames())
			}

			out, err = bs.ExtractNumericMetric(77, mode, withNames)
			require.ErrorIs(t, err, errs.ErrMetricNamesUnavailable, "no blob of the source knows a name")
			require.Nil(t, out)
		}
	})

	t.Run("a source with names", func(t *testing.T) {
		bs := extractTestSet(t, []extractTestMember{named(0, "cpu.usage"), named(1, "cpu.usage")})
		id := hash.ID("cpu.usage")
		want := extractSourcePoints(t, bs, extractReadID(id))
		for _, mode := range modes {
			out, err := bs.ExtractNumericMetric(id, mode)
			require.NoError(t, err)
			requireNamed(t, requireExtractReadsBack(t, out, want, extractReadName("cpu.usage")), "cpu.usage")

			byName, err := bs.ExtractNumericMetricByName("cpu.usage", mode)
			require.NoError(t, err)
			require.Equal(t, out, byName)
		}
	})

	t.Run("a name over a source that stores its hash alone", func(t *testing.T) {
		id := hash.ID("cpu.usage")
		bs := extractTestSet(t, []extractTestMember{byID(0, id), byID(1, id)})
		want := extractSourcePoints(t, bs, extractReadID(id))

		out, err := bs.ExtractNumericMetricByName("cpu.usage", 15)
		require.NoError(t, err)
		for _, o := range requireExtractReadsBack(t, out, want, extractReadName("cpu.usage")) {
			require.False(t, o.HasMetricNames(), "the source carries no names, so the output carries none")
		}

		out, err = bs.ExtractNumericMetricByName("cpu.usage", 15, withNames)
		require.NoError(t, err)
		requireNamed(t, requireExtractReadsBack(t, out, want, extractReadName("cpu.usage")), "cpu.usage")
	})

	t.Run("a stripped member ahead of a named one keeps the name", func(t *testing.T) {
		// cnA and cnB hash to cnH. The set binds cnH to cnA, the first name, and gives it the stripped member's points.
		bs := extractTestSet(t, []extractTestMember{byID(0, cnH), byID(1, cnH), named(2, cnA), named(3, cnB)})
		want := extractSourcePoints(t, bs, extractReadID(cnH))
		require.Len(t, want, 60)
		require.Equal(t, want, extractSourcePoints(t, bs, extractReadName(cnA)))

		for _, mode := range modes {
			for selector, extract := range map[string]func() ([][]byte, error){
				"by ID":   func() ([][]byte, error) { return bs.ExtractNumericMetric(cnH, mode) },
				"by name": func() ([][]byte, error) { return bs.ExtractNumericMetricByName(cnA, mode) },
			} {
				out, err := extract()
				require.NoError(t, err, selector)
				decoded := requireExtractReadsBack(t, out, want, extractReadName(cnA))
				// Also the output blobs that hold stripped points only carry the name.
				requireNamed(t, decoded, cnA)
				for i, o := range decoded {
					require.False(t, o.HasMetricName(cnB), "%s: output blob %d must not match the other name", selector, i)
				}
				back, err := DecodeBlobSet(out...)
				require.NoError(t, err)
				_, ok := back.NumericMetricByName(cnB)
				require.False(t, ok, "%s: the set built from the output must not match the other name", selector)
			}
		}

		wantB := extractSourcePoints(t, bs, extractReadName(cnB))
		require.Len(t, wantB, 20)
		out, err := bs.ExtractNumericMetricByName(cnB, ExtractSingleBlob)
		require.NoError(t, err)
		requireNamed(t, requireExtractReadsBack(t, out, wantB, extractReadName(cnB)), cnB)
	})

	t.Run("a named member without points still gives the name", func(t *testing.T) {
		blobs := extractTestSet(t, []extractTestMember{named(0, cnA), byID(1, cnH), named(2, cnB)}).numericBlobs
		blobs[0].index.sorted[0].Count = 0
		bs := NewBlobSet(blobs, nil)
		want := extractSourcePoints(t, bs, extractReadID(cnH))
		require.Len(t, want, 20, "the stripped member's points")

		for _, mode := range modes {
			out, err := bs.ExtractNumericMetric(cnH, mode)
			require.NoError(t, err)
			decoded := requireExtractReadsBack(t, out, want, extractReadName(cnA))
			requireNamed(t, decoded, cnA)
			require.False(t, decoded[0].HasMetricName(cnB))

			named, err := bs.ExtractNumericMetric(cnH, mode, withNames)
			require.NoError(t, err, "the name is known, so asking for names is no error")
			require.Equal(t, out, named)

			byName, err := bs.ExtractNumericMetricByName(cnA, mode)
			require.NoError(t, err)
			require.Equal(t, out, byName)
		}
	})

	t.Run("one blob where two names share an ID", func(t *testing.T) {
		for _, opts := range [][]NumericEncoderOption{nil, {WithBlobLayoutV2()}} {
			blob := extractDecode(t, encodeCollisionNumeric(t, opts...))
			bs := NewBlobSet([]NumericBlob{blob}, nil)

			wantA := extractSourcePoints(t, bs, extractReadID(cnH))
			require.Len(t, wantA, 2, "the ID resolves to the first entry")
			out, err := blob.ExtractMetric(cnH, ExtractSingleBlob)
			require.NoError(t, err)
			requireNamed(t, requireExtractReadsBack(t, out, wantA, extractReadName(cnA)), cnA)

			wantB := extractSourcePoints(t, bs, extractReadName(cnB))
			require.Len(t, wantB, 3)
			out, err = blob.ExtractMetricByName(cnB, ExtractSingleBlob)
			require.NoError(t, err)
			requireNamed(t, requireExtractReadsBack(t, out, wantB, extractReadName(cnB)), cnB)

			// The first entry without points is the metric the ID means: an error, and not the entry after it.
			blob.index.sorted = slices.Clone(blob.index.sorted)
			blob.index.sorted[0].Count = 0
			out, err = blob.ExtractMetric(cnH, ExtractSingleBlob)
			require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
			require.Nil(t, out)
		}
	})

	t.Run("a name that is absent while its hash is held under another name", func(t *testing.T) {
		bs := extractTestSet(t, []extractTestMember{named(0, cnA), named(1, cnA)})
		for name, extract := range map[string]func() ([][]byte, error){
			"the set":  func() ([][]byte, error) { return bs.ExtractNumericMetricByName(cnB, 15) },
			"one blob": func() ([][]byte, error) { return bs.numericBlobs[0].ExtractMetricByName(cnB, 15) },
		} {
			out, err := extract()
			require.ErrorIs(t, err, errs.ErrMetricNotFound, name)
			require.Nil(t, out, name)
		}
	})

	t.Run("an empty name is a name", func(t *testing.T) {
		// Only a blob another writer made holds an empty name.
		// The source knows it as the metric's name, so the output is started by it, which the encoder refuses:
		// an error, and not an output that drops the name.
		// The encoder writes no such blob, so one is made of a decoded blob: the name and, as its hash, the ID.
		emptyID := hash.ID("")
		member := named(0, "cpu.usage")
		member.opts = []NumericEncoderOption{WithBlobLayoutV2()}
		blobs := extractTestSet(t, []extractTestMember{member}).numericBlobs
		blobs[0].index.names = []string{""}
		blobs[0].index.sorted[0].MetricID = emptyID
		blobs[0].index.sortedIDs = []uint64{emptyID}
		bs := NewBlobSet(blobs, nil)
		h, ok := bs.NumericMetricByName("")
		require.True(t, ok, "the source reads the metric by its empty name")
		require.Equal(t, 20, h.Len())

		idOnly := extractTestSet(t, []extractTestMember{byID(0, emptyID)})
		for name, extract := range map[string]func() ([][]byte, error){
			"one blob by ID":         func() ([][]byte, error) { return blobs[0].ExtractMetric(emptyID, ExtractSingleBlob) },
			"the set by ID":          func() ([][]byte, error) { return bs.ExtractNumericMetric(emptyID, 7) },
			"one blob by name":       func() ([][]byte, error) { return blobs[0].ExtractMetricByName("", ExtractSingleBlob) },
			"the set by name":        func() ([][]byte, error) { return bs.ExtractNumericMetricByName("", ExtractPerSourceBlob) },
			"by name over its hash":  func() ([][]byte, error) { return idOnly.ExtractNumericMetricByName("", ExtractSingleBlob) },
			"one blob over its hash": func() ([][]byte, error) { return idOnly.numericBlobs[0].ExtractMetricByName("", 7) },
		} {
			out, err := extract()
			require.ErrorIs(t, err, errs.ErrInvalidMetricName, name)
			require.Nil(t, out, name)
		}

		// By ID, a source that stores the hash alone knows no name, and is extracted by ID.
		out, err := idOnly.ExtractNumericMetric(emptyID, ExtractSingleBlob)
		require.NoError(t, err)
		requireExtractReadsBack(t, out, extractSourcePoints(t, idOnly, extractReadID(emptyID)), extractReadID(emptyID))
	})

	t.Run("a metric the source does not hold as numeric", func(t *testing.T) {
		bs, _ := handleTestSet(t, handleTestSetMembers(), true)
		for name, extract := range map[string]func() ([][]byte, error){
			"held as text":  func() ([][]byte, error) { return bs.ExtractNumericMetricByName("text.only", 10) },
			"text by ID":    func() ([][]byte, error) { return bs.ExtractNumericMetric(hash.ID("text.only"), 10) },
			"absent":        func() ([][]byte, error) { return bs.ExtractNumericMetricByName("absent", 10) },
			"absent by ID":  func() ([][]byte, error) { return bs.ExtractNumericMetric(12345, 10) },
			"an empty set":  func() ([][]byte, error) { return BlobSet{}.ExtractNumericMetric(1, 10) },
			"a single blob": func() ([][]byte, error) { return bs.numericBlobs[0].ExtractMetric(12345, 10) },
			"by name there": func() ([][]byte, error) { return bs.numericBlobs[0].ExtractMetricByName("absent", 10) },
		} {
			out, err := extract()
			require.ErrorIs(t, err, errs.ErrMetricNotFound, name)
			require.Nil(t, out, name)
		}

		// A name held as numeric and as text is extracted from the numeric blobs.
		want := extractSourcePoints(t, bs, extractReadName("both"))
		out, err := bs.ExtractNumericMetricByName("both", ExtractSingleBlob)
		require.NoError(t, err)
		requireExtractReadsBack(t, out, want, extractReadName("both"))
	})
}

func TestExtractNumeric_MembersWithoutPoints(t *testing.T) {
	// Members 0, 2 and 4 hold the metric without points; member 0 is encoded otherwise than the members with points.
	build := func(empty ...int) BlobSet {
		members := make([]extractTestMember, 5)
		for k := range members {
			members[k] = extractTestMember{metrics: []handleTestMetric{extractTestMetric(1, "m", k, 20)}}
		}
		members[0].opts = []NumericEncoderOption{WithValueEncoding(format.TypeRaw), WithBigEndian()}
		blobs := extractTestSet(t, members).numericBlobs
		for _, k := range empty {
			blobs[k].index.sorted[0].Count = 0
		}

		return NewBlobSet(blobs, nil)
	}

	bs := build(0, 2, 4)
	want := extractSourcePoints(t, bs, extractReadID(1))
	require.Len(t, want, 40)

	out, err := bs.ExtractNumericMetric(1, ExtractPerSourceBlob)
	require.NoError(t, err)
	decoded := requireExtractReadsBack(t, out, want, extractReadID(1))
	require.Len(t, decoded, 2, "one output blob for each member with points")
	for _, o := range decoded {
		require.Equal(t, format.TypeGorilla, o.valEncType, "the settings are the first member's with points")
		require.False(t, o.IsBigEndian())
	}

	for _, pointsPerBlob := range []int{15, ExtractSingleBlob} {
		out, err = bs.ExtractNumericMetric(1, pointsPerBlob)
		require.NoError(t, err)
		requireExtractReadsBack(t, out, want, extractReadID(1))
	}

	// Held, with no points anywhere: an error of its own, apart from a metric that is absent.
	out, err = build(0, 1, 2, 3, 4).ExtractNumericMetric(1, ExtractSingleBlob)
	require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
	require.Nil(t, out)
	_, err = bs.ExtractNumericMetric(2, ExtractSingleBlob)
	require.ErrorIs(t, err, errs.ErrMetricNotFound)
}

func TestExtractNumeric_Limits(t *testing.T) {
	// source builds two members that hold total points of one metric between them.
	source := func(total int, opts ...NumericEncoderOption) BlobSet {
		members := make([]extractTestMember, 2)
		counts := []int{total - 10, 10}
		for k := range members {
			ts := make([]int64, counts[k])
			vals := make([]float64, counts[k])
			for i := range ts {
				ts[i] = handleTestStart + int64(k)*3_600_000_000 + int64(i)*1000
				vals[i] = float64(i % 50)
			}
			members[k] = extractTestMember{metrics: []handleTestMetric{{id: 1, ts: ts, vals: vals}}, opts: opts}
		}

		return extractTestSet(t, members)
	}
	encodings := func(tsEnc, valEnc format.EncodingType) []NumericEncoderOption {
		return []NumericEncoderOption{WithTimestampEncoding(tsEnc), WithValueEncoding(valEnc)}
	}

	v1 := []struct {
		tsEnc, valEnc format.EncodingType
		limit         int
	}{
		{format.TypeDelta, format.TypeGorilla, 6553},
		{format.TypeDeltaPacked, format.TypeRaw, 7281},
		{format.TypeRaw, format.TypeRaw, 8191},
	}
	for _, tt := range v1 {
		t.Run(fmt.Sprintf("v1 %s %s", tt.tsEnc, tt.valEnc), func(t *testing.T) {
			bs := source(tt.limit, encodings(tt.tsEnc, tt.valEnc)...)
			out, err := bs.ExtractNumericMetric(1, ExtractSingleBlob)
			require.NoError(t, err)
			requireExtractReadsBack(t, out, extractSourcePoints(t, bs, extractReadID(1)), extractReadID(1))

			bs = source(tt.limit+1, encodings(tt.tsEnc, tt.valEnc)...)
			for _, pointsPerBlob := range []int{ExtractSingleBlob, tt.limit + 1, math.MaxInt} {
				out, err = bs.ExtractNumericMetric(1, pointsPerBlob)
				require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
				require.Nil(t, out)
			}

			// The count that matters is the one a blob would hold: the same source divided passes, whatever N says.
			for _, pointsPerBlob := range []int{tt.limit, ExtractPerSourceBlob} {
				out, err = bs.ExtractNumericMetric(1, pointsPerBlob)
				require.NoError(t, err)
				requireExtractReadsBack(t, out, extractSourcePoints(t, bs, extractReadID(1)), extractReadID(1))
			}

			// The layout is the caller's to change.
			out, err = bs.ExtractNumericMetric(1, ExtractSingleBlob, WithExtractEncoderOptions(WithBlobLayoutV2()))
			require.NoError(t, err)
			requireExtractReadsBack(t, out, extractSourcePoints(t, bs, extractReadID(1)), extractReadID(1))
		})
	}

	t.Run("the limit is checked before a column is read", func(t *testing.T) {
		blobs := source(6554).numericBlobs
		blobs[0].index.sorted[0].ValueLength -= 3
		out, err := NewBlobSet(blobs, nil).ExtractNumericMetric(1, ExtractSingleBlob)
		require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
		require.ErrorContains(t, err, "settings allow", "the limit, and not the damaged column, fails the call")
		require.Nil(t, out)
	})

	t.Run("an encoding option changes the limit", func(t *testing.T) {
		bs := source(8191, encodings(format.TypeRaw, format.TypeRaw)...)
		out, err := bs.ExtractNumericMetric(1, ExtractSingleBlob, WithExtractEncoderOptions(WithValueEncoding(format.TypeGorilla)))
		require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
		require.Nil(t, out)
	})

	t.Run("v2 index entry forms", func(t *testing.T) {
		for _, tt := range []struct {
			total    int
			extended bool
		}{{math.MaxUint16, false}, {math.MaxUint16 + 1, true}} {
			bs := source(tt.total, WithBlobLayoutV2(), WithValueEncoding(format.TypeRaw))
			out, err := bs.ExtractNumericMetric(1, ExtractSingleBlob)
			require.NoError(t, err)
			requireExtractReadsBack(t, out, extractSourcePoints(t, bs, extractReadID(1)), extractReadID(1))
			require.Equal(t, tt.extended, extractHeader(t, out[0]).Flag.IsV2Ext(), "%d points", tt.total)
		}
	})
}

func TestExtractNumeric_Errors(t *testing.T) {
	tagged := []NumericEncoderOption{WithTagsEnabled(true)}
	build := func() []NumericBlob {
		members := make([]extractTestMember, 3)
		for k := range members {
			members[k] = extractTestMember{
				metrics: []handleTestMetric{extractTestMetric(1, "m", k, 40), extractTestMetric(2, "other", k, 40)},
				opts:    tagged,
			}
		}

		return extractTestSet(t, members).numericBlobs
	}

	t.Run("an invalid point count", func(t *testing.T) {
		bs := NewBlobSet(build(), nil)
		for _, pointsPerBlob := range []int{-2, math.MinInt} {
			out, err := bs.ExtractNumericMetric(1, pointsPerBlob)
			require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
			require.Nil(t, out)
		}
	})

	t.Run("a truncated column", func(t *testing.T) {
		cuts := map[string]func(e *section.NumericIndexEntry){
			"timestamp": func(e *section.NumericIndexEntry) { e.TimestampLength -= 3 },
			"value":     func(e *section.NumericIndexEntry) { e.ValueLength -= 3 },
			"tag":       func(e *section.NumericIndexEntry) { e.TagLength -= 3 },
		}
		for column, cut := range cuts {
			for _, member := range []int{0, 2} {
				blobs := build()
				cut(&blobs[member].index.sorted[0])
				bs := NewBlobSet(blobs, nil)

				for _, pointsPerBlob := range []int{25, ExtractPerSourceBlob, ExtractSingleBlob} {
					out, err := bs.ExtractNumericMetric(1, pointsPerBlob)
					require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints, "%s column of member %d", column, member)
					require.ErrorContains(t, err, column+" column")
					require.Nil(t, out)
				}

				// The damage is in metric 1 alone: metric 2 of the same blobs is extracted.
				want := extractSourcePoints(t, bs, extractReadID(2))
				out, err := bs.ExtractNumericMetric(2, 25)
				require.NoError(t, err, "%s column of member %d", column, member)
				requireExtractReadsBack(t, out, want, extractReadID(2))
			}
		}
	})

	t.Run("encoder options of the other kind", func(t *testing.T) {
		bs := NewBlobSet(build(), nil)
		out, err := bs.ExtractNumericMetric(1, 25, WithExtractTextEncoderOptions(WithTextTagsEnabled(true)))
		require.ErrorIs(t, err, errs.ErrInvalidExtractOption)
		require.Nil(t, out)

		out, err = bs.ExtractNumericMetric(1, 25, WithExtractTextEncoderOptions())
		require.NoError(t, err, "an option that carries none does nothing")
		require.NotEmpty(t, out)
	})

	t.Run("nil options", func(t *testing.T) {
		bs := NewBlobSet(build(), nil)
		for _, opts := range [][]ExtractOption{{nil}, {WithExtractEncoderOptions(nil)}, {WithExtractStartTime(nil)}} {
			out, err := bs.ExtractNumericMetric(1, 25, opts...)
			require.ErrorIs(t, err, errs.ErrInvalidExtractOption)
			require.Nil(t, out)
		}
	})

	t.Run("an encoder option the encoder refuses", func(t *testing.T) {
		bs := NewBlobSet(build(), nil)
		out, err := bs.ExtractNumericMetric(1, 25, WithExtractEncoderOptions(WithValueEncoding(format.TypeDelta)))
		require.Error(t, err)
		require.Nil(t, out)
	})

	t.Run("an error after the first output blob returns none", func(t *testing.T) {
		// The start times run out at the second output blob.
		ts := []int64{math.MaxInt64, math.MaxInt64, math.MaxInt64}
		blob := handleTestBlob(t, []handleTestMetric{{id: 1, ts: ts, vals: []float64{1, 2, 3}}}, false)
		out, err := blob.ExtractMetric(1, 1)
		require.ErrorIs(t, err, errs.ErrInvalidExtractOption)
		require.Nil(t, out)

		out, err = blob.ExtractMetric(1, ExtractSingleBlob)
		require.NoError(t, err, "one blob needs one start time")
		require.Len(t, out, 1)

		// A start time the header cannot store, at the second output blob.
		blob = handleTestBlob(t, []handleTestMetric{{id: 1, ts: []int64{1, 2, 3}, vals: []float64{1, 2, 3}}}, false)
		out, err = blob.ExtractMetric(1, 1, WithExtractStartTime(func(first int64) time.Time {
			if first == 2 {
				return time.UnixMicro(math.MaxInt64).Add(time.Hour)
			}

			return time.UnixMicro(first)
		}))
		require.ErrorIs(t, err, errs.ErrInvalidExtractOption)
		require.Nil(t, out)
	})
}

// TestExtractNumeric_AgreesWithVerify shortens one column of one metric by a few bytes at a time,
// in the encodings whose shortened columns a decoder still opens,
// and checks that the extraction fails exactly when Verify's walk of the blob does.
func TestExtractNumeric_AgreesWithVerify(t *testing.T) {
	cuts := map[string]func(e *section.NumericIndexEntry, n int) bool{
		"timestamp": func(e *section.NumericIndexEntry, n int) bool { e.TimestampLength -= n; return e.TimestampLength > 0 },
		"value":     func(e *section.NumericIndexEntry, n int) bool { e.ValueLength -= n; return e.ValueLength > 0 },
		"tag":       func(e *section.NumericIndexEntry, n int) bool { e.TagLength -= n; return e.TagLength >= 0 },
	}
	failed, passed := 0, 0
	for _, tsEnc := range []format.EncodingType{format.TypeDelta, format.TypeDeltaPacked} {
		for _, valEnc := range []format.EncodingType{format.TypeGorilla, format.TypeChimp} {
			source := handleTestBlob(t, handleTestMetrics(3, 100, handleTestAllUnique), false,
				WithTimestampEncoding(tsEnc), WithValueEncoding(valEnc), WithTagsEnabled(true))
			require.NoError(t, source.verify())

			for column, cut := range cuts {
				for n := 0; n < 400; n += 1 + n/8 {
					blob := source
					blob.index.sorted = slices.Clone(source.index.sorted)
					if !cut(&blob.index.sorted[1], n) {
						break
					}

					verifyErr := blob.verify()
					out, err := blob.ExtractMetric(2, 30)
					require.Equal(t, verifyErr == nil, err == nil,
						"%s %s: %s column shorter by %d: verify says %v, the extraction %v", tsEnc, valEnc, column, n, verifyErr, err)
					if err != nil {
						require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
						require.Nil(t, out)
						failed++

						continue
					}
					passed++
				}
			}
		}
	}
	require.Positive(t, failed, "some cut must damage a column")
	require.Positive(t, passed, "the whole column must pass")
	t.Logf("%d cuts failed both, %d passed both", failed, passed)
}

func TestExtractNumeric_StartTimes(t *testing.T) {
	t.Run("timestamps that repeat and go backwards", func(t *testing.T) {
		// A resent block: the points come back in the order stored, each blob later than the one before.
		ts := []int64{100, 200, 300, 200, 300, 300, 300, 50, 400}
		vals := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9}
		blob := handleTestBlob(t, []handleTestMetric{{id: 1, ts: ts, vals: vals}}, false)
		bs := NewBlobSet([]NumericBlob{blob}, nil)
		want := extractSourcePoints(t, bs, extractReadID(1))

		for pointsPerBlob, starts := range map[int][]int64{
			1: {100, 200, 300, 301, 302, 303, 304, 305, 400},
			2: {100, 300, 301, 302, 400},
			4: {100, 300, 400},
		} {
			out, err := blob.ExtractMetric(1, pointsPerBlob)
			require.NoError(t, err)
			decoded := requireExtractReadsBack(t, out, want, extractReadID(1))
			got := make([]int64, len(decoded))
			for i, o := range decoded {
				got[i] = o.startTimeMicros
			}
			require.Equal(t, starts, got, "%d points per blob", pointsPerBlob)
		}
	})

	t.Run("identical points in every blob", func(t *testing.T) {
		ts := slices.Repeat([]int64{7_000_000}, 12)
		vals := slices.Repeat([]float64{1.25}, 12)
		blob := handleTestBlob(t, []handleTestMetric{{id: 1, ts: ts, vals: vals}}, false)
		want := extractSourcePoints(t, NewBlobSet([]NumericBlob{blob}, nil), extractReadID(1))

		out, err := blob.ExtractMetric(1, 3)
		require.NoError(t, err)
		// Without distinct start times the four blobs would be the same bytes, and DecodeBlobSet would keep one.
		requireExtractReadsBack(t, out, want, extractReadID(1))
		require.Len(t, out, 4)
	})

	t.Run("another unit", func(t *testing.T) {
		const startMillis = handleTestStart / 1000
		ts := []int64{startMillis, startMillis + 1, startMillis + 1, startMillis + 5}
		blob := handleTestBlob(t, []handleTestMetric{{id: 1, ts: ts, vals: []float64{1, 2, 3, 4}}}, false)
		want := extractSourcePoints(t, NewBlobSet([]NumericBlob{blob}, nil), extractReadID(1))

		out, err := blob.ExtractMetric(1, 1, WithExtractStartTime(time.UnixMilli))
		require.NoError(t, err)
		decoded := requireExtractReadsBack(t, out, want, extractReadID(1))
		got := make([]time.Time, len(decoded))
		for i, o := range decoded {
			got[i] = o.StartTime()
		}
		first := time.UnixMilli(startMillis).UTC()
		require.Equal(t, []time.Time{
			first, first.Add(time.Millisecond), first.Add(time.Millisecond + time.Microsecond), first.Add(5 * time.Millisecond),
		}, got)
	})
}

func TestExtractNumeric_Ownership(t *testing.T) {
	metrics := []handleTestMetric{extractTestMetric(0, "cpu.usage", 0, 60)}
	for name, opts := range map[string][]NumericEncoderOption{
		"uncompressed": {WithTagsEnabled(true)},
		"compressed":   {WithTagsEnabled(true), WithTimestampCompression(format.CompressionZstd), WithValueCompression(format.CompressionS2)},
	} {
		t.Run(name, func(t *testing.T) {
			data := handleTestBlobBytes(t, handleTestStart, metrics, true, opts...)
			pristine := slices.Clone(data)

			// Borrowed names alias data, and an uncompressed payload is read in place.
			dec, err := NewNumericDecoderBorrowed(data)
			require.NoError(t, err)
			blob, err := dec.Decode()
			require.NoError(t, err)
			want := extractSourcePoints(t, NewBlobSet([]NumericBlob{blob}, nil), extractReadName("cpu.usage"))

			out, err := blob.ExtractMetricByName("cpu.usage", 25)
			require.NoError(t, err)
			require.Equal(t, pristine, data, "the source is not written to")
			requireExtractReadsBack(t, out, want, extractReadName("cpu.usage"))

			// Writing to an output blob changes neither the source, which is still read, nor the other output blobs.
			kept := make([][]byte, len(out))
			for i := range out {
				kept[i] = slices.Clone(out[i])
			}
			for i := range out[0] {
				out[0][i] = 0xff
			}
			require.Equal(t, pristine, data)
			require.Equal(t, want, extractSourcePoints(t, NewBlobSet([]NumericBlob{blob}, nil), extractReadName("cpu.usage")))
			require.Equal(t, kept[1:], out[1:])

			// Nothing of the source is left in the output: overwrite the source and read the output again.
			for i := range data {
				data[i] = 0xff
			}
			require.Equal(t, kept[1:], out[1:])
			requireExtractReadsBack(t, kept, want, extractReadName("cpu.usage"))
		})
	}
}

func TestExtractNumeric_Concurrent(t *testing.T) {
	bs, _ := handleTestSet(t, handleTestSetMembers(), true, WithTagsEnabled(true), WithSharedTimestamps())
	calls := []func() ([][]byte, error){
		func() ([][]byte, error) { return bs.ExtractNumericMetricByName("all", 7) },
		func() ([][]byte, error) { return bs.ExtractNumericMetricByName("all", ExtractSingleBlob) },
		func() ([][]byte, error) { return bs.ExtractNumericMetricByName("some", ExtractPerSourceBlob) },
		func() ([][]byte, error) {
			return bs.ExtractNumericMetricByName("all", 30, WithExtractEncoderOptions(WithValueEncoding(format.TypeALP)))
		},
		func() ([][]byte, error) { return bs.numericBlobs[0].ExtractMetricByName("both", 9) },
	}
	want := make([][][]byte, len(calls))
	for i, call := range calls {
		out, err := call()
		require.NoError(t, err)
		want[i] = out
	}

	var wg sync.WaitGroup
	got := make([][][][]byte, 8)
	for g := range got {
		got[g] = make([][][]byte, len(calls))
		wg.Go(func() {
			for i, call := range calls {
				out, err := call()
				if err == nil {
					got[g][i] = out
				}
			}
		})
	}
	wg.Wait()

	for g := range got {
		require.Equal(t, want, got[g], "goroutine %d", g)
	}
}
