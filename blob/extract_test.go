package blob

import (
	"bytes"
	"math"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/errs"
	"github.com/arloliu/mebo/format"
	"github.com/arloliu/mebo/internal/options"
)

// extractEncodeOnly makes an extraction encode every output blob, also where it could copy a column.
func extractEncodeOnly() ExtractOption {
	return options.NoError(func(cfg *extractConfig) { cfg.noCopy = true })
}

// extractCountCopies makes an extraction add the output blobs it copied to *n.
func extractCountCopies(n *int) ExtractOption {
	return options.NoError(func(cfg *extractConfig) { cfg.copied = n })
}

// requireExtractConcurrent runs every call from eight goroutines at once and requires each to return what it returns alone.
func requireExtractConcurrent(t *testing.T, calls []func() ([][]byte, error)) {
	t.Helper()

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

func TestExtractChunkSizes(t *testing.T) {
	tests := []struct {
		name          string
		pointsPerBlob int
		members       []int
		want          []int
	}{
		{name: "fixed count, last one short", pointsPerBlob: 7, members: []int{20, 20}, want: []int{7, 7, 7, 7, 7, 5}},
		{name: "fixed count divides evenly", pointsPerBlob: 10, members: []int{20, 20}, want: []int{10, 10, 10, 10}},
		{name: "one point per blob", pointsPerBlob: 1, members: []int{2, 1}, want: []int{1, 1, 1}},
		{name: "count equal to the total", pointsPerBlob: 40, members: []int{20, 20}, want: []int{40}},
		{name: "count above the total", pointsPerBlob: math.MaxInt, members: []int{20, 20}, want: []int{40}},
		{name: "per source blob", pointsPerBlob: ExtractPerSourceBlob, members: []int{3, 20, 1}, want: []int{3, 20, 1}},
		{name: "single blob", pointsPerBlob: ExtractSingleBlob, members: []int{3, 20, 1}, want: []int{24}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			total, err := extractTotal(tt.members)
			require.NoError(t, err)
			got, err := extractChunkSizes(tt.pointsPerBlob, tt.members, total)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}

	_, err := extractChunkSizes(-2, []int{20}, 20)
	require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
}

// TestExtractTotal checks the sum of the members' points at the most one call takes,
// which on a 32-bit platform a set of large members reaches:
// past it the sum, or the size in bytes of the columns decoded from it, would not fit an int.
func TestExtractTotal(t *testing.T) {
	const limit = extractMaxPoints
	require.LessOrEqual(t, uint64(limit), uint64(math.MaxInt)/uint64(unsafe.Sizeof("")), "a tag column of that many points fits")
	require.LessOrEqual(t, uint64(limit), uint64(math.MaxInt)/8, "a timestamp or value column of that many points fits")

	total, err := extractTotal([]int{limit - 5, 2, 3})
	require.NoError(t, err)
	require.Equal(t, limit, total)

	for _, members := range [][]int{
		{limit, 1}, {limit - 5, 2, 4}, {limit/2 + 1, limit/2 + 1}, {math.MaxInt, 1}, {math.MaxInt, math.MaxInt}, {1, math.MaxInt},
	} {
		total, err = extractTotal(members)
		require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
		require.Zero(t, total)
	}
}

// TestCopiedBlobSize checks the size of a copied blob at the limit of the header's offsets,
// and with parts whose sum passes an int on a 32-bit platform: an error, which makes the extraction encode the blob.
func TestCopiedBlobSize(t *testing.T) {
	size, err := copiedBlobSize(32, 0, 16, 100, 800, 0)
	require.NoError(t, err)
	require.Equal(t, 948, size)

	size, err = copiedBlobSize(32, 16, maxBlobBytes-48)
	require.NoError(t, err)
	require.Equal(t, maxBlobBytes, size)

	for _, parts := range [][]int{
		{32, 16, maxBlobBytes - 47},
		{32, 1004, 16, maxBlobBytes - 512, 8},
		{math.MaxInt, math.MaxInt, math.MaxInt},
		{math.MaxInt, 1},
	} {
		size, err = copiedBlobSize(parts...)
		require.ErrorIs(t, err, errs.ErrBlobSizeExceedsLimit, "%v", parts)
		require.Zero(t, size)
	}
}

func TestExtractStartTimes(t *testing.T) {
	const maxMicros, minMicros = math.MaxInt64, math.MinInt64
	nanos := func(ts int64) time.Time { return time.Unix(0, ts) }

	tests := []struct {
		name    string
		convert func(int64) time.Time
		first   []int64 // the first timestamp of each output blob
		want    []int64 // the start times in Unix microseconds; shorter than first when the next one is an error
	}{
		{name: "increasing timestamps are kept", first: []int64{10, 20, 35}, want: []int64{10, 20, 35}},
		{name: "a repeated timestamp moves one microsecond on", first: []int64{10, 10, 10}, want: []int64{10, 11, 12}},
		{name: "a timestamp that goes back follows the blob before", first: []int64{10, 3, 4, 50}, want: []int64{10, 11, 12, 50}},
		{name: "the lowest timestamp", first: []int64{minMicros, minMicros}, want: []int64{minMicros, minMicros + 1}},
		{name: "an adjustment reaches the highest", first: []int64{maxMicros - 1, 0}, want: []int64{maxMicros - 1, maxMicros}},
		{name: "nothing later than the highest", first: []int64{maxMicros, maxMicros}, want: []int64{maxMicros}},
		{name: "nothing later after an adjustment to the highest", first: []int64{maxMicros - 1, 0, 0}, want: []int64{maxMicros - 1, maxMicros}},
		{name: "milliseconds", convert: time.UnixMilli, first: []int64{5, 6}, want: []int64{5000, 6000}},
		{
			name: "results under a microsecond apart count as equal", convert: nanos,
			first: []int64{100, 200, 1700}, want: []int64{0, 1, 2},
		},
		{
			name:    "a conversion after the range",
			convert: func(int64) time.Time { return time.UnixMicro(maxMicros).Add(time.Microsecond) },
			first:   []int64{1}, want: []int64{},
		},
		{
			// The header drops what is finer than a microsecond, so these are the last microsecond it stores.
			name:    "the last microsecond and a nanosecond",
			convert: func(int64) time.Time { return time.UnixMicro(maxMicros).Add(time.Nanosecond) },
			first:   []int64{1}, want: []int64{maxMicros},
		},
		{
			name:    "the last microsecond and 999 nanoseconds",
			convert: func(int64) time.Time { return time.UnixMicro(maxMicros).Add(999 * time.Nanosecond) },
			first:   []int64{1}, want: []int64{maxMicros},
		},
		{
			name:    "a conversion before the range",
			convert: func(int64) time.Time { return time.UnixMicro(minMicros).Add(-time.Microsecond) },
			first:   []int64{1}, want: []int64{},
		},
		{
			name:    "a nanosecond before the range",
			convert: func(int64) time.Time { return time.UnixMicro(minMicros).Add(-time.Nanosecond) },
			first:   []int64{1}, want: []int64{},
		},
		{
			name:    "the ends of the range convert",
			convert: time.UnixMicro,
			first:   []int64{minMicros, maxMicros}, want: []int64{minMicros, maxMicros},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			starts := extractStartTimes{convert: tt.convert}
			for i, first := range tt.first {
				start, err := starts.next(first)
				if i >= len(tt.want) {
					require.ErrorIs(t, err, errs.ErrInvalidExtractOption)

					return
				}
				require.NoError(t, err)
				require.Equal(t, tt.want[i], start.UnixMicro(), "start time of blob %d", i)
			}
			require.Len(t, tt.want, len(tt.first), "an error was expected")
		})
	}
}

// The types below stand in for an option by embedding one, as a caller's own type can.
type (
	wrappedExtractOption struct{ ExtractOption }
	wrappedNumericOption struct{ NumericEncoderOption }
	wrappedTextOption    struct{ TextEncoderOption }
	// wrappedUnexported holds its option in an unexported field, which the nil check must read all the same.
	wrappedUnexported struct{ *wrappedExtractOption }
	// The next two embed an option at two depths, of which the language takes the direct one.
	wrappedTwoDepths struct {
		wrappedExtractOption
		ExtractOption
	}
	wrappedTwoNumeric struct {
		wrappedNumericOption
		NumericEncoderOption
	}
	// wrappedCycle can point at itself beside the option it stands for.
	wrappedCycle struct {
		*wrappedCycle
		ExtractOption
	}
)

func TestExtractConfig_NilOptions(t *testing.T) {
	// A nil pointer inside the option interface is not a nil interface, and options.Apply would dereference it all the same.
	var (
		typedNilNumeric *options.Func[*NumericEncoderConfig]
		typedNilExtract *options.Func[*extractConfig]
	)

	tests := []struct {
		name string
		opts []ExtractOption
	}{
		{name: "nil option", opts: []ExtractOption{nil}},
		{name: "nil option after a valid one", opts: []ExtractOption{WithExtractStartTime(time.UnixMilli), nil}},
		{name: "nil option pointer", opts: []ExtractOption{typedNilExtract}},
		{name: "nil numeric encoder option", opts: []ExtractOption{WithExtractEncoderOptions(WithTagsEnabled(true), nil)}},
		{name: "nil numeric encoder option pointer", opts: []ExtractOption{WithExtractEncoderOptions(typedNilNumeric)}},
		{name: "nil text encoder option", opts: []ExtractOption{WithExtractTextEncoderOptions(nil)}},
		{name: "nil pointer to a type that embeds an option", opts: []ExtractOption{(*wrappedExtractOption)(nil)}},
		{
			name: "nil pointer to a type that embeds a numeric encoder option",
			opts: []ExtractOption{WithExtractEncoderOptions((*wrappedNumericOption)(nil))},
		},
		{
			name: "nil pointer to a type that embeds a text encoder option",
			opts: []ExtractOption{WithExtractTextEncoderOptions((*wrappedTextOption)(nil))},
		},
		{name: "a type that embeds a nil option", opts: []ExtractOption{wrappedExtractOption{}}},
		{name: "pointer to a type that embeds a nil option", opts: []ExtractOption{&wrappedExtractOption{}}},
		{
			name: "a type that embeds a nil pointer to one that embeds an option",
			opts: []ExtractOption{wrappedExtractOption{(*wrappedExtractOption)(nil)}},
		},
		{
			name: "a type around one that embeds a nil option",
			opts: []ExtractOption{wrappedExtractOption{&wrappedExtractOption{wrappedExtractOption{}}}},
		},
		{name: "a nil pointer in an unexported field", opts: []ExtractOption{wrappedUnexported{}}},
		{name: "a nil option under an unexported field", opts: []ExtractOption{wrappedUnexported{&wrappedExtractOption{}}}},
		{
			name: "a type that embeds a nil numeric encoder option",
			opts: []ExtractOption{WithExtractEncoderOptions(wrappedNumericOption{})},
		},
		{
			name: "a type that embeds a nil text encoder option",
			opts: []ExtractOption{WithExtractTextEncoderOptions(&wrappedTextOption{})},
		},
		{
			name: "a nil direct option beside a deeper one",
			opts: []ExtractOption{wrappedTwoDepths{wrappedExtractOption: wrappedExtractOption{WithExtractStartTime(time.UnixMilli)}}},
		},
		{
			name: "a nil direct numeric encoder option beside a deeper one",
			opts: []ExtractOption{WithExtractEncoderOptions(
				wrappedTwoNumeric{wrappedNumericOption: wrappedNumericOption{WithTagsEnabled(true)}})},
		},
		{
			name: "nil numeric encoder option after one the encoder refuses",
			opts: []ExtractOption{WithExtractEncoderOptions(WithTimestampEncoding(format.TypeGorilla), nil)},
		},
		{name: "nil start time function", opts: []ExtractOption{WithExtractStartTime(nil)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := newExtractConfig(tt.opts)
			require.ErrorIs(t, err, errs.ErrInvalidExtractOption)
			require.Nil(t, cfg)
		})
	}
}

// TestExtractConfig_WrappedOptions checks that a caller's type that embeds an option is applied like the option.
func TestExtractConfig_WrappedOptions(t *testing.T) {
	cfg, err := newExtractConfig([]ExtractOption{
		&wrappedExtractOption{WithExtractStartTime(time.UnixMilli)},
		wrappedExtractOption{WithExtractEncoderOptions(&wrappedNumericOption{WithTagsEnabled(true)})},
		WithExtractTextEncoderOptions(wrappedTextOption{WithTextTagsEnabled(true)}),
		wrappedUnexported{&wrappedExtractOption{WithExtractEncoderOptions()}},
		// The direct option is the one applied, also beside a deeper one that is nil.
		wrappedTwoDepths{ExtractOption: WithExtractEncoderOptions(wrappedTwoNumeric{NumericEncoderOption: WithBigEndian()})},
	})
	require.NoError(t, err)
	require.Len(t, cfg.numericOpts, 2)
	require.Len(t, cfg.textOpts, 1)
	require.Equal(t, int64(3000), cfg.startTime(3).UnixMicro())

	cycle := &wrappedCycle{ExtractOption: WithExtractStartTime(time.UnixMicro)}
	cycle.wrappedCycle = cycle
	cfg, err = newExtractConfig([]ExtractOption{cycle})
	require.NoError(t, err)
	require.NotNil(t, cfg.startTime)

	// An option the encoder refuses is not a nil one: its error is the encoder's to report.
	cfg, err = newExtractConfig([]ExtractOption{WithExtractEncoderOptions(WithTimestampEncoding(format.TypeGorilla))})
	require.NoError(t, err)
	require.Len(t, cfg.numericOpts, 1)
}

func TestExtractConfig_CollectsInOrder(t *testing.T) {
	cfg, err := newExtractConfig([]ExtractOption{
		WithExtractEncoderOptions(WithTagsEnabled(false)),
		WithExtractEncoderOptions(),
		WithExtractTextEncoderOptions(),
		WithExtractEncoderOptions(WithTagsEnabled(true), WithBigEndian()),
		WithExtractStartTime(time.UnixMilli),
	})
	require.NoError(t, err)
	require.Len(t, cfg.numericOpts, 3)
	require.Empty(t, cfg.textOpts)
	require.Equal(t, int64(7000), cfg.startTime(7).UnixMicro())

	cfg, err = newExtractConfig(nil)
	require.NoError(t, err)
	require.Nil(t, cfg.startTime)
}

// TestBlobBase_CompressionRecord pins the size every numeric handle part embeds,
// and checks that both decoders record how they found the payloads compressed.
func TestBlobBase_CompressionRecord(t *testing.T) {
	require.Equal(t, uintptr(16), unsafe.Sizeof(blobBase{}))

	// A blob that no decoder produced reads as uncompressed.
	require.Equal(t, format.CompressionNone, blobBase{}.timestampCompression())
	require.Equal(t, format.CompressionNone, blobBase{}.valueCompression())

	types := []format.CompressionType{format.CompressionNone, format.CompressionZstd, format.CompressionS2, format.CompressionLZ4}
	ts, vals, _ := handleTestSeries(20, 0, 1)
	metrics := []handleTestMetric{{id: 1, name: "m", ts: ts, vals: vals}}
	for _, tsComp := range types {
		for _, valComp := range types {
			blob := handleTestBlob(t, metrics, false, WithTimestampCompression(tsComp), WithValueCompression(valComp))
			require.Equal(t, tsComp, blob.timestampCompression(), "timestamps %s, values %s", tsComp, valComp)
			require.Equal(t, valComp, blob.valueCompression(), "timestamps %s, values %s", tsComp, valComp)
		}
	}

	for _, comp := range types {
		enc, err := NewTextEncoder(time.UnixMicro(handleTestStart), WithTextDataCompression(comp))
		require.NoError(t, err)
		require.NoError(t, enc.StartMetricID(1, 1))
		require.NoError(t, enc.AddDataPoint(handleTestStart, "v", ""))
		require.NoError(t, enc.EndMetric())
		data, err := enc.Finish()
		require.NoError(t, err)
		dec, err := NewTextDecoder(data)
		require.NoError(t, err)
		blob, err := dec.Decode()
		require.NoError(t, err)
		require.Equal(t, comp, blob.timestampCompression(), "text data %s", comp)
	}
}

// TestExtract_NamesHashToTheirIDs pins what the extraction relies on when it starts an output blob by a name
// it read from the source: a decoder refuses a blob whose name does not hash to its entry's ID,
// so the ID the output is written under is the one the metric was asked for by.
func TestExtract_NamesHashToTheirIDs(t *testing.T) {
	flip := func(data []byte) []byte {
		i := bytes.Index(data, []byte("cpu.usage"))
		require.Positive(t, i)
		data[i+8] = 'f'

		return data
	}
	numeric := []handleTestMetric{extractTestMetric(0, "cpu.usage", 0, 20)}
	text := textTestMember{metrics: []textTestMetric{textTestMetricOf(0, "cpu.usage", 0, 20)}, names: true}

	for name, data := range map[string][]byte{
		"numeric":    flip(handleTestBlobBytes(t, handleTestStart, numeric, true)),
		"numeric v2": flip(handleTestBlobBytes(t, handleTestStart, numeric, true, WithBlobLayoutV2())),
		"text":       flip(textTestBlobBytes(t, handleTestStart, text)),
	} {
		_, err := DecodeBlobSet(data)
		require.ErrorIs(t, err, errs.ErrHashMismatch, name)

		if name == "text" {
			dec, err := NewTextDecoderBorrowed(data)
			require.NoError(t, err)
			_, err = dec.Decode()
			require.ErrorIs(t, err, errs.ErrHashMismatch, "%s, names borrowed", name)

			continue
		}
		dec, err := NewNumericDecoderBorrowed(data)
		require.NoError(t, err)
		_, err = dec.Decode()
		require.ErrorIs(t, err, errs.ErrHashMismatch, "%s, names borrowed", name)
	}
}
