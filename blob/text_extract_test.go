package blob

import (
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/errs"
	"github.com/arloliu/mebo/format"
	"github.com/arloliu/mebo/internal/hash"
	"github.com/arloliu/mebo/section"
)

// textTestMetric is one metric of a text extraction test blob.
type textTestMetric struct {
	id   uint64
	name string
	ts   []int64
	vals []string
	tags []string
}

// textTestMember is one member of a text extraction test set: the metrics it holds and its encoder options.
// With names, the metrics are started by name, which stores the names unless an option says otherwise.
type textTestMember struct {
	metrics []textTestMetric
	names   bool
	opts    []TextEncoderOption
}

// textExtractRead reads the extracted metric from a set built from the output.
type textExtractRead func(bs BlobSet) iter.Seq2[int, TextDataPoint]

func textReadID(id uint64) textExtractRead {
	return func(bs BlobSet) iter.Seq2[int, TextDataPoint] { return bs.AllTexts(id) }
}

func textReadName(name string) textExtractRead {
	return func(bs BlobSet) iter.Seq2[int, TextDataPoint] { return bs.AllTextsByName(name) }
}

func textPoints(seq iter.Seq2[int, TextDataPoint]) []TextDataPoint {
	var points []TextDataPoint
	for _, dp := range seq {
		points = append(points, dp)
	}

	return points
}

// textTestMetricOf returns points points of one metric for member k of a set, later than those of the member before.
// The timestamps are 10 s apart with a jitter, the values repeat and the tags cycle.
func textTestMetricOf(id uint64, name string, k, points int) textTestMetric {
	m := textTestMetric{id: id, name: name, ts: make([]int64, points), vals: make([]string, points), tags: make([]string, points)}
	for i := range points {
		m.ts[i] = handleTestStart + int64(k)*3_600_000_000 + int64(i)*10_000_000 + int64(i%3)*17
		m.vals[i] = fmt.Sprintf("state-%d-%d", id%5, (k*points+i)%7)
		m.tags[i] = fmt.Sprintf("host=%d", i%4)
	}

	return m
}

func textTestBlobBytes(tb testing.TB, start int64, m textTestMember) []byte {
	tb.Helper()
	enc, err := NewTextEncoder(time.UnixMicro(start), m.opts...)
	require.NoError(tb, err)
	for _, metric := range m.metrics {
		if m.names {
			require.NoError(tb, enc.StartMetricName(metric.name, len(metric.ts)))
		} else {
			require.NoError(tb, enc.StartMetricID(metric.id, len(metric.ts)))
		}
		for i := range metric.ts {
			require.NoError(tb, enc.AddDataPoint(metric.ts[i], metric.vals[i], metric.tags[i]))
		}
		require.NoError(tb, enc.EndMetric())
	}
	data, err := enc.Finish()
	require.NoError(tb, err)

	return data
}

func textDecode(tb testing.TB, data []byte) TextBlob {
	tb.Helper()
	dec, err := NewTextDecoder(data)
	require.NoError(tb, err)
	blob, err := dec.Decode()
	require.NoError(tb, err)

	return blob
}

func textHeader(t *testing.T, data []byte) section.TextHeader {
	t.Helper()
	var header section.TextHeader
	require.NoError(t, header.Parse(data[:section.HeaderSize]))

	return header
}

// textTestSet builds a set of the members, each blob starting an hour after the one before.
func textTestSet(tb testing.TB, members []textTestMember) BlobSet {
	tb.Helper()
	blobs := make([]TextBlob, len(members))
	for k, m := range members {
		blobs[k] = textDecode(tb, textTestBlobBytes(tb, handleTestStart+int64(k)*3_600_000_000, m))
	}

	return NewBlobSet(nil, blobs)
}

// requireTextReadsBack checks the first rule of an extraction for a text metric: every output blob is complete
// and holds one metric, their start times strictly increase, and a set built from them in the order returned or reversed,
// from the encoded blobs or from decoded ones, reads the points want.
// It returns the decoded output blobs in the order returned.
func requireTextReadsBack(t *testing.T, out [][]byte, want []TextDataPoint, read textExtractRead) []TextBlob {
	t.Helper()
	require.NotEmpty(t, out)

	blobs := make([]TextBlob, len(out))
	total := 0
	for i, data := range out {
		require.NoError(t, Verify(data), "output blob %d", i)
		blobs[i] = textDecode(t, data)
		require.Equal(t, 1, blobs[i].MetricCount(), "output blob %d", i)
		total += int(blobs[i].index.sorted[0].Count)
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
		"NewBlobSet as returned":    NewBlobSet(nil, blobs),
		"NewBlobSet reversed":       NewBlobSet(nil, reversedBlobs),
	} {
		require.Equal(t, want, textPoints(read(bs)), name)
	}

	return blobs
}

// TestExtractText_SeedBlobs runs every mode over every text decoder fuzz seed:
// both timestamp encodings with every data compression, with tags and big-endian, and without names.
// One blob extracted whole is a copy, and gives the bytes the encoder writes.
func TestExtractText_SeedBlobs(t *testing.T) {
	for i, data := range textFuzzSeeds(t) {
		blob := textDecode(t, data)
		bs := NewBlobSet(nil, []TextBlob{blob})
		names := blob.MetricNames()

		for m, id := range blob.MetricIDs() {
			want := textPoints(bs.AllTexts(id))
			require.Len(t, want, blob.Len(id))

			for _, pointsPerBlob := range []int{7, ExtractPerSourceBlob, ExtractSingleBlob, blob.Len(id)} {
				wantCopied := 1
				if pointsPerBlob == 7 {
					wantCopied = 0
				}
				out := requireCopyEqualsEncode(t, wantCopied, func(opts ...ExtractOption) ([][]byte, error) {
					return blob.ExtractMetric(id, pointsPerBlob, opts...)
				})
				decoded := requireTextReadsBack(t, out, want, textReadID(id))

				for _, o := range decoded {
					require.Equal(t, blob.tsEncType, o.tsEncType, "seed %d", i)
					require.Equal(t, blob.IsBigEndian(), o.IsBigEndian(), "seed %d", i)
					require.Equal(t, blob.compression, o.compression, "seed %d", i)
					require.Equal(t, blob.HasTag(), o.HasTag(), "seed %d", i)
					require.Equal(t, blob.HasMetricNames(), o.HasMetricNames(), "seed %d: a name the blob knows is kept", i)
				}

				if len(names) > 0 {
					byName, err := blob.ExtractMetricByName(names[m], pointsPerBlob)
					require.NoError(t, err)
					require.Equal(t, out, byName, "seed %d: by name and by ID give the same blobs", i)
					require.Equal(t, []string{names[m]}, decoded[0].MetricNames())
				}
			}
		}
	}
}

func TestExtractText_SetModes(t *testing.T) {
	// Four members; "all" has 20 points in each, "some" 20 in the second and the fourth.
	members := make([]textTestMember, 4)
	for k := range members {
		members[k] = textTestMember{metrics: []textTestMetric{textTestMetricOf(1, "all", k, 20)}, names: true}
		if k%2 == 1 {
			members[k].metrics = append(members[k].metrics, textTestMetricOf(2, "some", k, 20))
		}
	}
	bs := textTestSet(t, members)

	modes := []struct {
		pointsPerBlob int
		sizes         map[string][]int
	}{
		{7, map[string][]int{"all": {7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 3}, "some": {7, 7, 7, 7, 7, 5}}},
		{20, map[string][]int{"all": {20, 20, 20, 20}, "some": {20, 20}}},
		{30, map[string][]int{"all": {30, 30, 20}, "some": {30, 10}}},
		{math.MaxInt, map[string][]int{"all": {80}, "some": {40}}},
		{ExtractPerSourceBlob, map[string][]int{"all": {20, 20, 20, 20}, "some": {20, 20}}},
		{ExtractSingleBlob, map[string][]int{"all": {80}, "some": {40}}},
	}

	for _, name := range []string{"all", "some"} {
		want := textPoints(bs.AllTextsByName(name))
		for _, mode := range modes {
			t.Run(fmt.Sprintf("%s/%d", name, mode.pointsPerBlob), func(t *testing.T) {
				out, err := bs.ExtractTextMetricByName(name, mode.pointsPerBlob)
				require.NoError(t, err)
				decoded := requireTextReadsBack(t, out, want, textReadName(name))

				sizes := make([]int, len(decoded))
				for i, o := range decoded {
					sizes[i] = int(o.index.sorted[0].Count)
					require.Equal(t, []string{name}, o.MetricNames())
				}
				require.Equal(t, mode.sizes[name], sizes)
				require.Equal(t, want[0].Ts, decoded[0].startTimeMicros, "a blob starts at its first point")

				byID, err := bs.ExtractTextMetric(hash.ID(name), mode.pointsPerBlob)
				require.NoError(t, err)
				require.Equal(t, out, byID, "by name and by ID give the same blobs")
			})
		}
	}

	out, err := bs.ExtractTextMetricByName("all", 1)
	require.NoError(t, err)
	require.Len(t, out, 80)
	requireTextReadsBack(t, out, textPoints(bs.AllTextsByName("all")), textReadName("all"))
}

func TestExtractText_Settings(t *testing.T) {
	metric := func(k int) textTestMetric { return textTestMetricOf(1, "m", k, 20) }
	other := func(k int) textTestMetric { return textTestMetricOf(2, "other", k, 20) }
	bs := textTestSet(t, []textTestMember{
		// The first member does not hold the metric, so the second gives the settings.
		{metrics: []textTestMetric{other(0)}, opts: []TextEncoderOption{WithTextTimestampEncoding(format.TypeRaw)}},
		{metrics: []textTestMetric{metric(1), other(1)}, opts: []TextEncoderOption{
			WithTextTimestampEncoding(format.TypeDelta), WithTextDataCompression(format.CompressionS2), WithTextBigEndian(),
		}},
		{metrics: []textTestMetric{metric(2)}, opts: []TextEncoderOption{
			WithTextTimestampEncoding(format.TypeRaw), WithTextDataCompression(format.CompressionLZ4),
		}},
	})
	want := textPoints(bs.AllTexts(1))

	type settings struct {
		tsEnc     format.EncodingType
		comp      format.CompressionType
		bigEndian bool
	}
	base := settings{tsEnc: format.TypeDelta, comp: format.CompressionS2, bigEndian: true}

	tests := []struct {
		name string
		opts []TextEncoderOption
		want settings
	}{
		{name: "the source's settings", want: base},
		{
			name: "timestamp encoding", opts: []TextEncoderOption{WithTextTimestampEncoding(format.TypeRaw)},
			want: settings{tsEnc: format.TypeRaw, comp: base.comp, bigEndian: true},
		},
		{
			name: "data compression", opts: []TextEncoderOption{WithTextDataCompression(format.CompressionNone)},
			want: settings{tsEnc: base.tsEnc, comp: format.CompressionNone, bigEndian: true},
		},
		{
			name: "byte order", opts: []TextEncoderOption{WithTextLittleEndian()},
			want: settings{tsEnc: base.tsEnc, comp: base.comp},
		},
		{
			name: "the last setting wins",
			opts: []TextEncoderOption{WithTextDataCompression(format.CompressionNone), WithTextDataCompression(format.CompressionZstd)},
			want: settings{tsEnc: base.tsEnc, comp: format.CompressionZstd, bigEndian: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, pointsPerBlob := range []int{15, ExtractPerSourceBlob, ExtractSingleBlob} {
				out, err := bs.ExtractTextMetric(1, pointsPerBlob, WithExtractTextEncoderOptions(tt.opts...))
				require.NoError(t, err)
				requireTextReadsBack(t, out, want, textReadID(1))
				for _, data := range out {
					flag := textHeader(t, data).Flag
					require.Equal(t, tt.want, settings{
						tsEnc: flag.GetTimestampEncoding(), comp: flag.GetDataCompression(), bigEndian: flag.IsBigEndian(),
					})
				}
			}
		})
	}

	t.Run("options given together and apart give the same blobs", func(t *testing.T) {
		together, err := bs.ExtractTextMetric(1, 15, WithExtractTextEncoderOptions(
			WithTextDataCompression(format.CompressionNone), WithTextLittleEndian(), WithTextDataCompression(format.CompressionLZ4)))
		require.NoError(t, err)
		apart, err := bs.ExtractTextMetric(1, 15,
			WithExtractTextEncoderOptions(WithTextDataCompression(format.CompressionNone)),
			WithExtractTextEncoderOptions(),
			WithExtractEncoderOptions(),
			WithExtractTextEncoderOptions(WithTextLittleEndian()),
			WithExtractTextEncoderOptions(WithTextDataCompression(format.CompressionLZ4)))
		require.NoError(t, err)
		require.Equal(t, together, apart)
		require.Equal(t, format.CompressionLZ4, textHeader(t, apart[0]).Flag.GetDataCompression())
	})

	t.Run("every data compression is taken over and copied", func(t *testing.T) {
		for _, comp := range []format.CompressionType{format.CompressionNone, format.CompressionZstd, format.CompressionS2, format.CompressionLZ4} {
			src := textTestSet(t, []textTestMember{{
				metrics: []textTestMetric{metric(0)}, opts: []TextEncoderOption{WithTextDataCompression(comp)},
			}})
			out := requireCopyEqualsEncode(t, 1, func(opts ...ExtractOption) ([][]byte, error) {
				return src.ExtractTextMetric(1, ExtractPerSourceBlob, opts...)
			})
			// The compression reached by option, over a source with another: still a copy of the records.
			plain := textTestSet(t, []textTestMember{{
				metrics: []textTestMetric{metric(0)}, opts: []TextEncoderOption{WithTextDataCompression(format.CompressionNone)},
			}})
			out = append(out, requireCopyEqualsEncode(t, 1, func(opts ...ExtractOption) ([][]byte, error) {
				return plain.ExtractTextMetric(1, ExtractSingleBlob,
					append(opts, WithExtractTextEncoderOptions(WithTextDataCompression(comp)))...)
			})...)
			for _, data := range out {
				require.Equal(t, comp, textHeader(t, data).Flag.GetDataCompression())
			}
		}
	})
}

func TestExtractText_Tags(t *testing.T) {
	tagsOn := []TextEncoderOption{WithTextTagsEnabled(true)}
	member := func(k int, tagged, emptyTags bool) textTestMember {
		m := textTestMetricOf(1, "m", k, 20)
		if emptyTags {
			m.tags = make([]string, len(m.ts))
		}
		if !tagged {
			return textTestMember{metrics: []textTestMetric{m}}
		}

		return textTestMember{metrics: []textTestMetric{m}, opts: tagsOn}
	}
	off := WithExtractTextEncoderOptions(WithTextTagsEnabled(false))
	on := WithExtractTextEncoderOptions(WithTextTagsEnabled(true))

	tests := []struct {
		name    string
		members []textTestMember
		// perSource is whether each output blob has tags when there is one per member:
		// an output blob has tags exactly when a member it was built from has them, also when they are all empty.
		perSource []bool
	}{
		{name: "every member", members: []textTestMember{member(0, true, false), member(1, true, false)}, perSource: []bool{true, true}},
		{name: "no member", members: []textTestMember{member(0, false, false), member(1, false, false)}, perSource: []bool{false, false}},
		{name: "the base without them", members: []textTestMember{member(0, false, false), member(1, true, false)}, perSource: []bool{false, true}},
		{
			name:      "the base alone",
			members:   []textTestMember{member(0, true, false), member(1, false, false), member(2, false, false)},
			perSource: []bool{true, false, false},
		},
		{name: "all empty", members: []textTestMember{member(0, true, true), member(1, true, true)}, perSource: []bool{true, true}},
	}

	hasTags := func(decoded []TextBlob) []bool {
		got := make([]bool, len(decoded))
		for i, o := range decoded {
			got[i] = o.HasTag()
		}

		return got
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bs := textTestSet(t, tt.members)
			want := textPoints(bs.AllTexts(1))
			tagged := slices.Contains(tt.perSource, true)

			// Per source blob every output blob is a copy, tagged or not as its member is.
			out := requireCopyEqualsEncode(t, len(tt.members), func(opts ...ExtractOption) ([][]byte, error) {
				return bs.ExtractTextMetric(1, ExtractPerSourceBlob, opts...)
			})
			require.Equal(t, tt.perSource, hasTags(requireTextReadsBack(t, out, want, textReadID(1))))

			// 30 points: the first output blob spans the first two members, the next holds what is left.
			out, err := bs.ExtractTextMetric(1, 30)
			require.NoError(t, err)
			spanning := []bool{tt.perSource[0] || tt.perSource[1], slices.Contains(tt.perSource[1:], true)}
			require.Equal(t, spanning[:len(out)], hasTags(requireTextReadsBack(t, out, want, textReadID(1))))

			for _, pointsPerBlob := range []int{30, 7, ExtractPerSourceBlob, ExtractSingleBlob} {
				// Turned on by option, every output blob has tags, and an untagged member is encoded to get them.
				copied := 0
				out, err := bs.ExtractTextMetric(1, pointsPerBlob, off, on, extractCountCopies(&copied))
				require.NoError(t, err)
				decoded := requireTextReadsBack(t, out, want, textReadID(1))
				require.NotContains(t, hasTags(decoded), false)
				if pointsPerBlob == ExtractPerSourceBlob {
					require.Equal(t, len(slices.DeleteFunc(slices.Clone(tt.perSource), func(b bool) bool { return !b })), copied)
				}

				for name, opts := range map[string][]ExtractOption{"off": {off}, "on then off": {on, off}} {
					out, err := bs.ExtractTextMetric(1, pointsPerBlob, opts...)
					if tagged {
						require.ErrorIs(t, err, errs.ErrInvalidExtractOption, name)
						require.Nil(t, out, name)

						continue
					}
					require.NoError(t, err, name)
					require.NotContains(t, hasTags(requireTextReadsBack(t, out, want, textReadID(1))), true)
				}
			}
		})
	}
}

func TestExtractText_Identity(t *testing.T) {
	named := func(k int, name string, opts ...TextEncoderOption) textTestMember {
		return textTestMember{metrics: []textTestMetric{textTestMetricOf(0, name, k, 20)}, names: true, opts: opts}
	}
	byID := func(k int, id uint64) textTestMember {
		return textTestMember{metrics: []textTestMetric{textTestMetricOf(id, "", k, 20)}}
	}
	withoutNames := WithExtractTextEncoderOptions(WithoutMetricNames())
	modes := []int{15, ExtractPerSourceBlob, ExtractSingleBlob}

	requireNamed := func(t *testing.T, decoded []TextBlob, name string) {
		t.Helper()
		for i, o := range decoded {
			require.Equal(t, []string{name}, o.MetricNames(), "output blob %d", i)
		}
	}

	t.Run("a source without names, by ID", func(t *testing.T) {
		bs := textTestSet(t, []textTestMember{byID(0, 77), byID(1, 77)})
		want := textPoints(bs.AllTexts(77))
		for _, mode := range modes {
			out, err := bs.ExtractTextMetric(77, mode)
			require.NoError(t, err)
			for _, o := range requireTextReadsBack(t, out, want, textReadID(77)) {
				require.False(t, o.HasMetricNames())
			}
		}
	})

	t.Run("a source with names", func(t *testing.T) {
		bs := textTestSet(t, []textTestMember{named(0, "job.state"), named(1, "job.state")})
		id := hash.ID("job.state")
		want := textPoints(bs.AllTexts(id))
		for _, mode := range modes {
			out, err := bs.ExtractTextMetric(id, mode)
			require.NoError(t, err)
			requireNamed(t, requireTextReadsBack(t, out, want, textReadName("job.state")), "job.state")

			// Leaving the name out is the caller's choice, and the one way a known name is dropped.
			out, err = bs.ExtractTextMetric(id, mode, withoutNames)
			require.NoError(t, err)
			for _, o := range requireTextReadsBack(t, out, want, textReadName("job.state")) {
				require.False(t, o.HasMetricNames())
			}
		}
	})

	t.Run("a name over a source that stores its hash alone", func(t *testing.T) {
		// Started by name, a text blob carries the name: the text encoder writes one by default.
		id := hash.ID("job.state")
		for name, members := range map[string][]textTestMember{
			"started by ID":         {byID(0, id), byID(1, id)},
			"started without names": {named(0, "job.state", WithoutMetricNames()), named(1, "job.state", WithoutMetricNames())},
		} {
			bs := textTestSet(t, members)
			require.False(t, bs.textBlobs[0].HasMetricNames(), name)
			want := textPoints(bs.AllTexts(id))

			out, err := bs.ExtractTextMetricByName("job.state", 15)
			require.NoError(t, err, name)
			requireNamed(t, requireTextReadsBack(t, out, want, textReadName("job.state")), "job.state")

			out, err = bs.ExtractTextMetricByName("job.state", 15, withoutNames)
			require.NoError(t, err, name)
			for _, o := range requireTextReadsBack(t, out, want, textReadName("job.state")) {
				require.False(t, o.HasMetricNames(), name)
			}
		}
	})

	t.Run("a stripped member ahead of a named one keeps the name", func(t *testing.T) {
		// cnA and cnB hash to cnH. The set binds cnH to cnA, the first name, and gives it the stripped members' points.
		bs := textTestSet(t, []textTestMember{byID(0, cnH), byID(1, cnH), named(2, cnA), named(3, cnB)})
		want := textPoints(bs.AllTexts(cnH))
		require.Len(t, want, 60)
		require.Equal(t, want, textPoints(bs.AllTextsByName(cnA)))

		for _, mode := range modes {
			for selector, extract := range map[string]func() ([][]byte, error){
				"by ID":   func() ([][]byte, error) { return bs.ExtractTextMetric(cnH, mode) },
				"by name": func() ([][]byte, error) { return bs.ExtractTextMetricByName(cnA, mode) },
			} {
				out, err := extract()
				require.NoError(t, err, selector)
				decoded := requireTextReadsBack(t, out, want, textReadName(cnA))
				requireNamed(t, decoded, cnA)
				for i, o := range decoded {
					require.False(t, o.HasMetricName(cnB), "%s: output blob %d must not match the other name", selector, i)
				}
				back, err := DecodeBlobSet(out...)
				require.NoError(t, err)
				require.Empty(t, textPoints(back.AllTextsByName(cnB)), selector)
			}
		}

		wantB := textPoints(bs.AllTextsByName(cnB))
		require.Len(t, wantB, 20)
		out, err := bs.ExtractTextMetricByName(cnB, ExtractSingleBlob)
		require.NoError(t, err)
		requireNamed(t, requireTextReadsBack(t, out, wantB, textReadName(cnB)), cnB)
	})

	t.Run("a named member without points still gives the name", func(t *testing.T) {
		blobs := textTestSet(t, []textTestMember{named(0, cnA), byID(1, cnH), named(2, cnB)}).textBlobs
		blobs[0].index.sorted[0].Count = 0
		bs := NewBlobSet(nil, blobs)
		want := textPoints(bs.AllTexts(cnH))
		require.Len(t, want, 20, "the stripped member's points")

		for _, mode := range modes {
			out, err := bs.ExtractTextMetric(cnH, mode)
			require.NoError(t, err)
			decoded := requireTextReadsBack(t, out, want, textReadName(cnA))
			requireNamed(t, decoded, cnA)
			require.False(t, decoded[0].HasMetricName(cnB))
		}
	})

	t.Run("an empty name is a name", func(t *testing.T) {
		// The encoder writes no such blob, so one is made of a decoded blob: the name and, as its hash, the ID.
		emptyID := hash.ID("")
		blobs := textTestSet(t, []textTestMember{named(0, "job.state")}).textBlobs
		blobs[0].index.names = []string{""}
		blobs[0].index.sorted[0].MetricID = emptyID
		blobs[0].index.byID = map[uint64]int{emptyID: 0}
		bs := NewBlobSet(nil, blobs)
		require.Len(t, textPoints(bs.AllTextsByName("")), 20, "the source reads the metric by its empty name")

		idOnly := textTestSet(t, []textTestMember{byID(0, emptyID)})
		for name, extract := range map[string]func() ([][]byte, error){
			"one blob by ID":        func() ([][]byte, error) { return blobs[0].ExtractMetric(emptyID, ExtractSingleBlob) },
			"the set by ID":         func() ([][]byte, error) { return bs.ExtractTextMetric(emptyID, 7) },
			"one blob by name":      func() ([][]byte, error) { return blobs[0].ExtractMetricByName("", ExtractSingleBlob) },
			"the set by name":       func() ([][]byte, error) { return bs.ExtractTextMetricByName("", ExtractPerSourceBlob) },
			"by name over its hash": func() ([][]byte, error) { return idOnly.ExtractTextMetricByName("", ExtractSingleBlob) },
		} {
			out, err := extract()
			require.ErrorIs(t, err, errs.ErrInvalidMetricName, name)
			require.Nil(t, out, name)
		}

		// By ID, a source that stores the hash alone knows no name, and is extracted by ID.
		out, err := idOnly.ExtractTextMetric(emptyID, ExtractSingleBlob)
		require.NoError(t, err)
		require.False(t, requireTextReadsBack(t, out, textPoints(idOnly.AllTexts(emptyID)), textReadID(emptyID))[0].HasMetricNames())
	})

	t.Run("one blob where two names share an ID", func(t *testing.T) {
		blob := textTestSet(t, []textTestMember{{
			metrics: []textTestMetric{textTestMetricOf(0, cnA, 0, 2), textTestMetricOf(0, cnB, 0, 3)}, names: true,
		}}).textBlobs[0]
		bs := NewBlobSet(nil, []TextBlob{blob})

		wantA := textPoints(bs.AllTexts(cnH))
		require.Len(t, wantA, 2, "the ID resolves to the first entry")
		out, err := blob.ExtractMetric(cnH, ExtractSingleBlob)
		require.NoError(t, err)
		requireNamed(t, requireTextReadsBack(t, out, wantA, textReadName(cnA)), cnA)

		wantB := textPoints(bs.AllTextsByName(cnB))
		require.Len(t, wantB, 3)
		out, err = blob.ExtractMetricByName(cnB, ExtractSingleBlob)
		require.NoError(t, err)
		requireNamed(t, requireTextReadsBack(t, out, wantB, textReadName(cnB)), cnB)

		// The first entry without points is the metric the ID means: an error, and not the entry after it.
		blob.index.sorted = slices.Clone(blob.index.sorted)
		blob.index.sorted[0].Count = 0
		out, err = blob.ExtractMetric(cnH, ExtractSingleBlob)
		require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
		require.Nil(t, out)
	})

	t.Run("a metric the source does not hold as text", func(t *testing.T) {
		// handleTestSet holds "text.only" and "both" as text, and "both" and "all" as numeric.
		bs, _ := handleTestSet(t, handleTestSetMembers(), true)
		for name, extract := range map[string]func() ([][]byte, error){
			"held as numeric": func() ([][]byte, error) { return bs.ExtractTextMetricByName("all", 10) },
			"numeric by ID":   func() ([][]byte, error) { return bs.ExtractTextMetric(hash.ID("all"), 10) },
			"absent":          func() ([][]byte, error) { return bs.ExtractTextMetricByName("absent", 10) },
			"an empty set":    func() ([][]byte, error) { return BlobSet{}.ExtractTextMetric(1, 10) },
			"a single blob":   func() ([][]byte, error) { return bs.textBlobs[0].ExtractMetric(12345, 10) },
			"by name there":   func() ([][]byte, error) { return bs.textBlobs[0].ExtractMetricByName("absent", 10) },
		} {
			out, err := extract()
			require.ErrorIs(t, err, errs.ErrMetricNotFound, name)
			require.Nil(t, out, name)
		}

		// A name held as numeric and as text: each method extracts its own kind.
		wantText := textPoints(bs.AllTextsByName("both"))
		require.Len(t, wantText, 3)
		out, err := bs.ExtractTextMetricByName("both", ExtractSingleBlob)
		require.NoError(t, err)
		requireTextReadsBack(t, out, wantText, textReadName("both"))

		numeric, err := bs.ExtractNumericMetricByName("both", ExtractSingleBlob)
		require.NoError(t, err)
		requireExtractReadsBack(t, numeric, extractSourcePoints(t, bs, extractReadName("both")), extractReadName("both"))
	})
}

func TestExtractText_Limits(t *testing.T) {
	// source builds two members that hold total points of one metric between them.
	source := func(total int) BlobSet {
		members := make([]textTestMember, 2)
		for k, points := range []int{total - 10, 10} {
			m := textTestMetric{id: 1, ts: make([]int64, points), vals: make([]string, points), tags: make([]string, points)}
			for i := range points {
				m.ts[i] = handleTestStart + int64(k)*3_600_000_000 + int64(i)*1000
				m.vals[i] = "v"
			}
			members[k] = textTestMember{metrics: []textTestMetric{m}}
		}

		return textTestSet(t, members)
	}

	bs := source(math.MaxUint16)
	out, err := bs.ExtractTextMetric(1, ExtractSingleBlob)
	require.NoError(t, err)
	requireTextReadsBack(t, out, textPoints(bs.AllTexts(1)), textReadID(1))

	// The most points one blob holds, copied whole.
	whole := textTestMetric{id: 1, ts: make([]int64, math.MaxUint16), vals: make([]string, math.MaxUint16), tags: make([]string, math.MaxUint16)}
	for i := range whole.ts {
		whole.ts[i] = handleTestStart + int64(i)*1000
		whole.vals[i] = "v"
	}
	full := textTestSet(t, []textTestMember{{metrics: []textTestMetric{whole}}})
	out = requireCopyEqualsEncode(t, 1, func(opts ...ExtractOption) ([][]byte, error) {
		return full.ExtractTextMetric(1, ExtractPerSourceBlob, opts...)
	})
	require.Equal(t, uint16(math.MaxUint16), requireTextReadsBack(t, out, textPoints(full.AllTexts(1)), textReadID(1))[0].index.sorted[0].Count)

	bs = source(math.MaxUint16 + 1)
	for _, pointsPerBlob := range []int{ExtractSingleBlob, math.MaxUint16 + 1, math.MaxInt} {
		out, err = bs.ExtractTextMetric(1, pointsPerBlob)
		require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
		require.Nil(t, out)
	}

	// The count that matters is the one a blob would hold.
	for _, pointsPerBlob := range []int{math.MaxUint16, ExtractPerSourceBlob} {
		out, err = bs.ExtractTextMetric(1, pointsPerBlob)
		require.NoError(t, err)
		requireTextReadsBack(t, out, textPoints(bs.AllTexts(1)), textReadID(1))
	}

	for _, pointsPerBlob := range []int{-2, math.MinInt} {
		out, err = bs.ExtractTextMetric(1, pointsPerBlob)
		require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints)
		require.Nil(t, out)
	}

	// An option the call cannot follow is reported before the limit, as it is for a numeric metric.
	out, err = bs.ExtractTextMetric(1, ExtractSingleBlob, WithExtractEncoderOptions(WithTagsEnabled(true)))
	require.ErrorIs(t, err, errs.ErrInvalidExtractOption)
	require.Nil(t, out)
}

func TestExtractText_Errors(t *testing.T) {
	build := func() []TextBlob {
		members := make([]textTestMember, 3)
		for k := range members {
			members[k] = textTestMember{
				metrics: []textTestMetric{textTestMetricOf(1, "m", k, 40), textTestMetricOf(2, "other", k, 40)},
				opts:    []TextEncoderOption{WithTextTagsEnabled(true)},
			}
		}

		return textTestSet(t, members).textBlobs
	}

	t.Run("damaged records", func(t *testing.T) {
		damage := map[string]func(e *section.TextIndexEntry){
			// The first metric's records, cut short and run on into the next metric's.
			"records end early":        func(e *section.TextIndexEntry) { e.Size -= 3 },
			"records leave bytes over": func(e *section.TextIndexEntry) { e.Size += 5 },
			"a count above the data":   func(e *section.TextIndexEntry) { e.Count += 2 },
		}
		for name, change := range damage {
			for _, member := range []int{0, 2} {
				blobs := build()
				change(&blobs[member].index.sorted[0])
				require.Error(t, blobs[member].verify(), name)
				bs := NewBlobSet(nil, blobs)

				for _, pointsPerBlob := range []int{25, ExtractPerSourceBlob, ExtractSingleBlob} {
					out, err := bs.ExtractTextMetric(1, pointsPerBlob)
					require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints, "%s in member %d", name, member)
					require.Nil(t, out)

					_, encodeErr := bs.ExtractTextMetric(1, pointsPerBlob, extractEncodeOnly())
					require.EqualError(t, encodeErr, err.Error(), "both ways of writing give the same error")
				}

				// The damage is in metric 1 alone: metric 2 of the same blobs is extracted.
				want := textPoints(bs.AllTexts(2))
				out, err := bs.ExtractTextMetric(2, 25)
				require.NoError(t, err, "%s in member %d", name, member)
				requireTextReadsBack(t, out, want, textReadID(2))
			}
		}
	})

	t.Run("a member without points is skipped unchecked", func(t *testing.T) {
		for _, leftover := range []bool{false, true} {
			blobs := build()
			blobs[1].index.sorted[0].Count = 0
			if !leftover {
				blobs[1].index.sorted[0].Size = 0
			}
			bs := NewBlobSet(nil, blobs)
			want := textPoints(bs.AllTexts(1))
			require.Len(t, want, 80)

			out, err := bs.ExtractTextMetric(1, ExtractPerSourceBlob)
			require.NoError(t, err)
			require.Len(t, requireTextReadsBack(t, out, want, textReadID(1)), 2)
		}

		blobs := build()
		for k := range blobs {
			blobs[k].index.sorted[0].Count = 0
		}
		out, err := NewBlobSet(nil, blobs).ExtractTextMetric(1, ExtractSingleBlob)
		require.ErrorIs(t, err, errs.ErrInvalidNumOfDataPoints, "held, with no points anywhere")
		require.Nil(t, out)
	})

	t.Run("options", func(t *testing.T) {
		bs := NewBlobSet(nil, build())
		for name, opts := range map[string][]ExtractOption{
			"numeric encoder options": {WithExtractEncoderOptions(WithTagsEnabled(true))},
			"a nil option":            {nil},
			"a nil text option":       {WithExtractTextEncoderOptions(nil)},
			"a nil start function":    {WithExtractStartTime(nil)},
			"tags off over tagged":    {WithExtractTextEncoderOptions(WithTextTagsEnabled(false))},
		} {
			out, err := bs.ExtractTextMetric(1, 25, opts...)
			require.ErrorIs(t, err, errs.ErrInvalidExtractOption, name)
			require.Nil(t, out, name)
		}

		out, err := bs.ExtractTextMetric(1, 25, WithExtractEncoderOptions())
		require.NoError(t, err, "an option that carries none does nothing")
		require.NotEmpty(t, out)

		out, err = bs.ExtractTextMetric(1, 25, WithExtractTextEncoderOptions(WithTextTimestampEncoding(format.TypeGorilla)))
		require.Error(t, err, "an encoding the text encoder refuses")
		require.Nil(t, out)
	})

	t.Run("an error after the first output blob returns none", func(t *testing.T) {
		m := textTestMetric{id: 1, ts: []int64{math.MaxInt64, math.MaxInt64}, vals: []string{"a", "b"}, tags: []string{"", ""}}
		blob := textTestSet(t, []textTestMember{{metrics: []textTestMetric{m}}}).textBlobs[0]
		out, err := blob.ExtractMetric(1, 1)
		require.ErrorIs(t, err, errs.ErrInvalidExtractOption, "the start times run out")
		require.Nil(t, out)
	})
}

// TestExtractText_StartTimes checks the timestamps of the output through every reader.
// A text blob's first delta timestamp is the difference from its start time, so the start time rule changes bytes.
func TestExtractText_StartTimes(t *testing.T) {
	// requireReaders reads the output set through each timestamp reader, which share one decoder but not one caller.
	requireReaders := func(t *testing.T, out [][]byte, want []TextDataPoint) {
		t.Helper()
		bs, err := DecodeBlobSet(out...)
		require.NoError(t, err)
		material := bs.MaterializeText()
		metric, ok := bs.MaterializeTextMetric(1)
		require.True(t, ok)
		require.Equal(t, len(want), metric.Len())

		// Each output blob read on its own, through the blob's readers and its materialized form.
		at := 0
		for _, data := range out {
			blob := textDecode(t, data)
			one := blob.Materialize()
			for i := range blob.Len(1) {
				ts, ok := blob.TimestampAt(1, i)
				require.True(t, ok)
				require.Equal(t, want[at].Ts, ts, "TextBlob.TimestampAt(%d)", i)
				ts, ok = one.TimestampAt(1, i)
				require.True(t, ok)
				require.Equal(t, want[at].Ts, ts, "materialized blob TimestampAt(%d)", i)
				at++
			}
		}
		require.Equal(t, len(want), at)
		for i, dp := range want {
			ts, ok := bs.TimestampAt(1, i)
			require.True(t, ok)
			require.Equal(t, dp.Ts, ts, "TimestampAt(%d)", i)
			at, ok := bs.TextAt(1, i)
			require.True(t, ok)
			require.Equal(t, dp, at, "TextAt(%d)", i)
			ts, ok = material.TimestampAt(1, i)
			require.True(t, ok)
			require.Equal(t, dp.Ts, ts, "materialized set TimestampAt(%d)", i)
			ts, ok = metric.TimestampAt(i)
			require.True(t, ok)
			require.Equal(t, dp.Ts, ts, "materialized metric TimestampAt(%d)", i)
		}
	}
	source := func(ts []int64, opts ...TextEncoderOption) (BlobSet, []TextDataPoint) {
		m := textTestMetric{id: 1, ts: ts, vals: make([]string, len(ts)), tags: make([]string, len(ts))}
		for i := range ts {
			m.vals[i] = fmt.Sprintf("v%d", i)
		}
		bs := textTestSet(t, []textTestMember{{metrics: []textTestMetric{m}, opts: opts}})

		return bs, textPoints(bs.AllTexts(1))
	}
	uncompressed := WithTextDataCompression(format.CompressionNone)

	t.Run("the first difference of a blob is zero", func(t *testing.T) {
		// The source blob starts at handleTestStart, long before its first point.
		bs, want := source([]int64{handleTestStart + 5_000_000_000, handleTestStart + 5_000_000_100, handleTestStart + 5_000_000_300}, uncompressed)
		require.Greater(t, bs.textBlobs[0].dataPayload[0], byte(0x7f), "the source's first difference takes several bytes")

		for _, pointsPerBlob := range []int{1, 2, ExtractSingleBlob} {
			for _, opts := range [][]ExtractOption{nil, {extractEncodeOnly()}} {
				out, err := bs.ExtractTextMetric(1, pointsPerBlob, opts...)
				require.NoError(t, err)
				for _, o := range requireTextReadsBack(t, out, want, textReadID(1)) {
					require.Zero(t, o.dataPayload[0], "a blob that starts at its first point")
				}
				requireReaders(t, out, want)
			}
		}

		// The copy wrote the first timestamp again in one byte where the source used several.
		out, err := bs.ExtractTextMetric(1, ExtractSingleBlob)
		require.NoError(t, err)
		require.Less(t, textHeader(t, out[0]).DataSize, textHeader(t, textTestBlobBytes(t, handleTestStart, textTestMember{
			metrics: []textTestMetric{{id: 1, ts: []int64{want[0].Ts, want[1].Ts, want[2].Ts}, vals: []string{"v0", "v1", "v2"}, tags: []string{"", "", ""}}},
			opts:    []TextEncoderOption{uncompressed},
		})).DataSize)
	})

	t.Run("repeated timestamps move the start time, and the first difference with it", func(t *testing.T) {
		bs, want := source([]int64{700, 700, 700, 650}, uncompressed)
		out, err := bs.ExtractTextMetric(1, 1)
		require.NoError(t, err)
		decoded := requireTextReadsBack(t, out, want, textReadID(1))
		starts := make([]int64, len(decoded))
		for i, o := range decoded {
			starts[i] = o.startTimeMicros
		}
		require.Equal(t, []int64{700, 701, 702, 703}, starts)
		require.NotZero(t, decoded[3].dataPayload[0], "the first difference is the timestamp less the adjusted start time")
		requireReaders(t, out, want)
	})

	t.Run("a copied blob with an adjusted start time", func(t *testing.T) {
		// Three members whose first timestamps do not increase: each is copied whole,
		// with its first difference written against a start time that is not its first point.
		members := make([]textTestMember, 3)
		for k, first := range []int64{9000, 9000, 4000} {
			m := textTestMetric{id: 1, ts: []int64{first, first + 10, first + 30}, vals: []string{"a", "b", "c"}, tags: []string{"", "", ""}}
			members[k] = textTestMember{metrics: []textTestMetric{m}, opts: []TextEncoderOption{uncompressed}}
		}
		bs := textTestSet(t, members)
		want := textPoints(bs.AllTexts(1))

		out := requireCopyEqualsEncode(t, 3, func(opts ...ExtractOption) ([][]byte, error) {
			return bs.ExtractTextMetric(1, ExtractPerSourceBlob, opts...)
		})
		decoded := requireTextReadsBack(t, out, want, textReadID(1))
		require.Equal(t, []int64{9000, 9001, 9002}, []int64{decoded[0].startTimeMicros, decoded[1].startTimeMicros, decoded[2].startTimeMicros})
		require.Zero(t, decoded[0].dataPayload[0])
		require.NotZero(t, decoded[1].dataPayload[0], "9000 against a start time of 9001")
		require.NotZero(t, decoded[2].dataPayload[0], "4000 against a start time of 9002")
		requireReaders(t, out, want)
	})

	t.Run("a first timestamp the source wrote longer than it needs", func(t *testing.T) {
		// The source's first difference is zero, written in two bytes where one would do.
		// The copy reads it by its length and writes it anew, which gives the encoder's bytes.
		bs, want := source([]int64{handleTestStart, handleTestStart + 7, handleTestStart + 9}, uncompressed)
		blob := bs.textBlobs[0]
		require.Zero(t, blob.dataPayload[0])
		blob.dataPayload = append([]byte{0x80, 0x00}, blob.dataPayload[1:]...)
		blob.index.sorted = slices.Clone(blob.index.sorted)
		blob.index.sorted[0].Size++
		require.NoError(t, blob.verify())
		require.Equal(t, want, textPoints(blob.All(1)))

		out := requireCopyEqualsEncode(t, 1, func(opts ...ExtractOption) ([][]byte, error) {
			return blob.ExtractMetric(1, ExtractSingleBlob, opts...)
		})
		requireTextReadsBack(t, out, want, textReadID(1))
		require.Equal(t, uint32(len(blob.dataPayload)-1), textHeader(t, out[0]).DataSize)
	})

	t.Run("another unit", func(t *testing.T) {
		const startMillis = handleTestStart / 1000
		bs, want := source([]int64{startMillis, startMillis + 1, startMillis + 1, startMillis + 5})
		for _, opts := range [][]ExtractOption{
			{WithExtractStartTime(time.UnixMilli)},
			{WithExtractStartTime(time.UnixMilli), extractEncodeOnly()},
		} {
			out, err := bs.ExtractTextMetric(1, 2, opts...)
			require.NoError(t, err)
			decoded := requireTextReadsBack(t, out, want, textReadID(1))
			require.Equal(t, time.UnixMilli(startMillis).UTC(), decoded[0].StartTime())
			require.Equal(t, time.UnixMilli(startMillis+1).UTC(), decoded[1].StartTime())
			requireReaders(t, out, want)
		}
	})

	t.Run("a difference that wraps", func(t *testing.T) {
		// The timestamps lie at one end of the range and the start times at the other:
		// the differences wrap in 64 bits, between the start time and the first point and between later points.
		bs, want := source([]int64{math.MinInt64 + 5, math.MaxInt64 - 3, math.MinInt64 + 9, 0}, WithTextTimestampEncoding(format.TypeDelta))
		farStart := func(first int64) time.Time { return time.UnixMicro(math.MaxInt64 - 100) }
		for _, pointsPerBlob := range []int{ExtractSingleBlob, 3} {
			for _, opts := range [][]ExtractOption{
				{WithExtractStartTime(farStart)},
				{WithExtractStartTime(farStart), extractEncodeOnly()},
			} {
				out, err := bs.ExtractTextMetric(1, pointsPerBlob, opts...)
				require.NoError(t, err)
				requireTextReadsBack(t, out, want, textReadID(1))
				requireReaders(t, out, want)
			}
		}
	})
}

func TestExtractText_CopyCondition(t *testing.T) {
	members := make([]textTestMember, 4)
	for k := range members {
		members[k] = textTestMember{metrics: []textTestMetric{textTestMetricOf(0, "job.state", k, 20)}, names: true}
	}
	textOpts := func(opts ...TextEncoderOption) []ExtractOption {
		return []ExtractOption{WithExtractTextEncoderOptions(opts...)}
	}

	for _, tsEnc := range []format.EncodingType{format.TypeDelta, format.TypeRaw} {
		for k := range members {
			members[k].opts = []TextEncoderOption{WithTextTimestampEncoding(tsEnc)}
		}
		bs := textTestSet(t, members)
		want := textPoints(bs.AllTextsByName("job.state"))
		otherEnc := format.TypeRaw
		// A delta record holds no multi-byte integer, so it is copied into either byte order; a raw one is not.
		otherOrder := 4
		if tsEnc == format.TypeRaw {
			otherEnc, otherOrder = format.TypeDelta, 0
		}

		tests := []struct {
			name          string
			pointsPerBlob int
			opts          []ExtractOption
			copied        int
		}{
			{name: "per source blob", pointsPerBlob: ExtractPerSourceBlob, copied: 4},
			{name: "a count equal to every member's", pointsPerBlob: 20, copied: 4},
			{name: "a count that meets one member's boundaries", pointsPerBlob: 30, copied: 1},
			{name: "a count that cuts every member", pointsPerBlob: 7},
			{name: "one blob of four members", pointsPerBlob: ExtractSingleBlob},
			{name: "another timestamp encoding", pointsPerBlob: ExtractPerSourceBlob, opts: textOpts(WithTextTimestampEncoding(otherEnc))},
			{name: "another byte order", pointsPerBlob: ExtractPerSourceBlob, opts: textOpts(WithTextBigEndian()), copied: otherOrder},
			{name: "another compression", pointsPerBlob: ExtractPerSourceBlob, opts: textOpts(WithTextDataCompression(format.CompressionLZ4)), copied: 4},
			{name: "tags turned on", pointsPerBlob: ExtractPerSourceBlob, opts: textOpts(WithTextTagsEnabled(true))},
			{name: "without names", pointsPerBlob: ExtractPerSourceBlob, opts: textOpts(WithoutMetricNames()), copied: 4},
			{name: "another unit", pointsPerBlob: ExtractPerSourceBlob, opts: []ExtractOption{WithExtractStartTime(time.UnixMilli)}, copied: 4},
		}

		for _, tt := range tests {
			t.Run(tsEnc.String()+"/"+tt.name, func(t *testing.T) {
				out := requireCopyEqualsEncode(t, tt.copied, func(opts ...ExtractOption) ([][]byte, error) {
					return bs.ExtractTextMetricByName("job.state", tt.pointsPerBlob, append(opts, tt.opts...)...)
				})
				requireTextReadsBack(t, out, want, textReadName("job.state"))
			})
		}
	}

	t.Run("a blob as long as a member that starts inside it", func(t *testing.T) {
		uneven := make([]textTestMember, 3)
		for k, points := range []int{10, 20, 20} {
			uneven[k] = textTestMember{metrics: []textTestMetric{textTestMetricOf(1, "", k, points)}}
		}
		bs := textTestSet(t, uneven)
		out := requireCopyEqualsEncode(t, 0, func(opts ...ExtractOption) ([][]byte, error) {
			return bs.ExtractTextMetric(1, 20, opts...)
		})
		requireTextReadsBack(t, out, textPoints(bs.AllTexts(1)), textReadID(1))
	})
}

// TestExtractText_CopyWritesTheEncodersBlob checks what the single-metric text writer puts in the header and the index.
func TestExtractText_CopyWritesTheEncodersBlob(t *testing.T) {
	long := strings.Repeat("x", 255)
	for _, tt := range []struct {
		name  string
		named bool
		opts  []TextEncoderOption
	}{
		{name: "delta"},
		{name: "delta with names and tags", named: true, opts: []TextEncoderOption{WithTextTagsEnabled(true)}},
		{name: "raw big-endian", named: true, opts: []TextEncoderOption{WithTextTimestampEncoding(format.TypeRaw), WithTextBigEndian()}},
		{name: "raw uncompressed with tags", opts: []TextEncoderOption{
			WithTextTimestampEncoding(format.TypeRaw), WithTextDataCompression(format.CompressionNone), WithTextTagsEnabled(true),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			metric := textTestMetricOf(3, "job.state", 0, 50)
			// Values and tags of every length a record holds, and bytes that are no valid UTF-8.
			metric.vals[0], metric.vals[1], metric.vals[2] = "", long, "\xff\xfe\x00"
			metric.tags[0], metric.tags[1], metric.tags[2] = long, "", "\x80"
			other := textTestMetricOf(9, "other", 0, 30)
			bs := textTestSet(t, []textTestMember{{metrics: []textTestMetric{other, metric}, names: tt.named, opts: tt.opts}})
			source := bs.textBlobs[0]
			id := source.MetricIDs()[1]
			want := textPoints(bs.AllTexts(id))

			out := requireCopyEqualsEncode(t, 1, func(opts ...ExtractOption) ([][]byte, error) {
				return bs.ExtractTextMetric(id, ExtractPerSourceBlob, opts...)
			})
			decoded := requireTextReadsBack(t, out, want, textReadID(id))[0]

			data := out[0]
			header := textHeader(t, data)
			require.Equal(t, uint32(1), header.MetricCount)
			require.Equal(t, metric.ts[0], header.StartTime)
			require.Equal(t, source.HasTag(), header.Flag.HasTag())
			require.Equal(t, tt.named, header.Flag.HasMetricNames())
			require.Equal(t, tt.named, header.IndexOffset > section.HeaderSize, "a names payload sits between the header and the index")
			require.Equal(t, header.IndexOffset+section.TextIndexEntrySize, header.DataOffset, "one index entry")
			require.Equal(t, len(decoded.dataPayload), int(header.DataSize), "the size of the records before compression")

			entry := decoded.index.sorted[0]
			require.Equal(t, id, entry.MetricID)
			require.Equal(t, uint16(50), entry.Count)
			require.Zero(t, entry.Offset)
			require.Equal(t, header.DataSize, entry.Size)

			if source.tsEncType == format.TypeRaw {
				require.Equal(t, byte(8), decoded.dataPayload[0], "a raw timestamp is a string of eight bytes")
			}
		})
	}
}

func TestExtractText_Ownership(t *testing.T) {
	for name, comp := range map[string]format.CompressionType{"uncompressed": format.CompressionNone, "compressed": format.CompressionZstd} {
		t.Run(name, func(t *testing.T) {
			data := textTestBlobBytes(t, handleTestStart, textTestMember{
				metrics: []textTestMetric{textTestMetricOf(0, "job.state", 0, 60)}, names: true,
				opts: []TextEncoderOption{WithTextDataCompression(comp), WithTextTagsEnabled(true)},
			})
			pristine := slices.Clone(data)

			// Borrowed names alias data, and uncompressed records are read in place.
			dec, err := NewTextDecoderBorrowed(data)
			require.NoError(t, err)
			blob, err := dec.Decode()
			require.NoError(t, err)
			want := textPoints(blob.AllByName("job.state"))

			encoded, err := blob.ExtractMetricByName("job.state", 25)
			require.NoError(t, err)
			copied := 0
			whole, err := blob.ExtractMetricByName("job.state", ExtractSingleBlob, extractCountCopies(&copied))
			require.NoError(t, err)
			require.Equal(t, 1, copied)
			require.Equal(t, pristine, data, "the source is not written to")

			kept := [][]byte{slices.Clone(whole[0]), slices.Clone(encoded[1]), slices.Clone(encoded[2])}
			for i := range encoded[0] {
				encoded[0][i] = 0xff
			}
			require.Equal(t, pristine, data)
			require.Equal(t, want, textPoints(blob.AllByName("job.state")), "the source still reads its points")

			// Nothing of the source is left in the output: overwrite the source and read the output again.
			for i := range data {
				data[i] = 0xff
			}
			require.Equal(t, kept, [][]byte{whole[0], encoded[1], encoded[2]})
			requireTextReadsBack(t, whole, want, textReadName("job.state"))
		})
	}
}

func TestExtractText_Concurrent(t *testing.T) {
	members := make([]textTestMember, 4)
	for k := range members {
		members[k] = textTestMember{
			metrics: []textTestMetric{textTestMetricOf(0, "job.state", k, 20), textTestMetricOf(0, "other", k, 20)},
			names:   true, opts: []TextEncoderOption{WithTextTagsEnabled(k%2 == 0)},
		}
	}
	bs := textTestSet(t, members)
	calls := []func() ([][]byte, error){
		func() ([][]byte, error) { return bs.ExtractTextMetricByName("job.state", 7) },
		func() ([][]byte, error) { return bs.ExtractTextMetricByName("job.state", ExtractSingleBlob) },
		func() ([][]byte, error) { return bs.ExtractTextMetricByName("other", ExtractPerSourceBlob) },
		func() ([][]byte, error) {
			return bs.ExtractTextMetricByName("job.state", 30,
				WithExtractTextEncoderOptions(WithTextTimestampEncoding(format.TypeRaw), WithTextDataCompression(format.CompressionS2)))
		},
		func() ([][]byte, error) { return bs.textBlobs[0].ExtractMetricByName("other", 9) },
	}
	requireExtractConcurrent(t, calls)
}
