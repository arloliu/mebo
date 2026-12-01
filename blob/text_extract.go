package blob

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/arloliu/mebo/errs"
	"github.com/arloliu/mebo/format"
	ienc "github.com/arloliu/mebo/internal/encoding"
	"github.com/arloliu/mebo/internal/options"
	"github.com/arloliu/mebo/internal/pool"
	"github.com/arloliu/mebo/section"
)

// textExtractMember is the share one source blob has of the text metric being extracted.
type textExtractMember struct {
	blob  *TextBlob
	entry section.TextIndexEntry
}

// textExtractSource is one text metric as resolved over the blobs it is extracted from.
type textExtractSource struct {
	extractSource
	members []textExtractMember // the blobs with points of the metric, in the source's order
}

// textExtractPoints holds every point of the metric, member after member.
type textExtractPoints struct {
	ts   []int64
	vals []string
	tags []string // nil when no member has tags; otherwise a member without them gives empty tags
}

// textExtractSettings is what the output blobs of one extraction are written with.
//
// A text blob's tag setting is part of every record, and the encoder keeps tags that are all empty,
// so the setting is decided for each output blob: it has tags when a source blob it is built from has them,
// or when the caller turned them on.
type textExtractSettings struct {
	tagged   []TextEncoderOption // the options of an output blob built from a tagged source blob
	untagged []TextEncoderOption // the options of one built from untagged source blobs only
	// probe is an encoder with the tagged options and the metric started as every output blob starts it.
	// A copied blob takes its header, byte order, codec and metric ID from it.
	probe      *TextEncoder
	names      []byte // the names payload of an output blob, nil when it carries none
	forcedTags bool   // the caller's options turn tags on, also over untagged source blobs
}

// extractTextMetric writes the text metric r resolves in blobs as single-metric blobs.
// It walks every record, which checks the source, and then writes each output blob:
// by copying the records of the source blob it coincides with, or by encoding its points with a new encoder.
func extractTextMetric(blobs []TextBlob, r setEntryResolver, pointsPerBlob int, opts []ExtractOption) ([][]byte, error) {
	cfg, err := newExtractConfig(opts)
	if err != nil {
		return nil, err
	}
	if len(cfg.numericOpts) > 0 {
		return nil, fmt.Errorf("%w: numeric encoder options given for a text metric", errs.ErrInvalidExtractOption)
	}

	src, err := resolveTextExtractSource(blobs, r)
	if err != nil {
		return nil, err
	}

	sizes, err := extractChunkSizes(pointsPerBlob, src.counts, src.total)
	if err != nil {
		return nil, err
	}

	// The options are judged before the limit, as for a numeric metric, so that both kinds fail alike.
	set, err := src.settings(cfg)
	if err != nil {
		return nil, err
	}
	if largest := slices.Max(sizes); largest > math.MaxUint16 {
		return nil, fmt.Errorf("%w: an output blob of %d points exceeds the %d a text blob holds of one metric",
			errs.ErrInvalidNumOfDataPoints, largest, math.MaxUint16)
	}

	points, err := src.decode()
	if err != nil {
		return nil, err
	}

	return src.write(cfg, &set, sizes, points)
}

// resolveTextExtractSource finds the metric in every blob, as the set's readers resolve it.
// A blob that holds the metric without points still counts for the metric's identity, and gives no points.
func resolveTextExtractSource(blobs []TextBlob, r setEntryResolver) (textExtractSource, error) {
	src := textExtractSource{members: make([]textExtractMember, 0, len(blobs))}

	var err error
	src.extractSource, err = resolveExtractSource(len(blobs),
		func(i int) *indexMaps[section.TextIndexEntry] { return &blobs[i].index }, r, "text",
		func(i int, entry *section.TextIndexEntry) bool {
			src.members = append(src.members, textExtractMember{blob: &blobs[i], entry: *entry})

			return blobs[i].HasTag()
		})

	return src, err
}

// ExtractMetric writes one text metric of the blob as blobs that hold that metric alone.
//
// It is the text form of NumericBlob.ExtractMetric.
// The output is encoded blobs, which DecodeBlobSet reads back in any order:
// the metric's timestamps, values and tags come back in the order the blob has them, nothing sorted or removed.
// Each output blob takes the blob's timestamp encoding, data compression and byte order,
// and the first timestamp of its points as its start time (see WithExtractStartTime),
// moved one microsecond past the blob before it when it would not be later.
//
// With the blob's own timestamp encoding and tag setting and all the metric's points in one output blob,
// the metric's records are copied as they are where that is possible; see BlobSet.ExtractTextMetric.
//
// An ID that two names of the blob share resolves to the first entry in index order.
//
// Parameters:
//   - metricID: The metric's ID
//   - pointsPerBlob: Points per output blob, or ExtractSingleBlob;
//     ExtractPerSourceBlob gives the same single blob here
//   - opts: Text encoder options to change the output's settings, and the start time conversion
//
// Returns:
//   - [][]byte: The output blobs in the order of their points; nil on error
//   - error: errs.ErrMetricNotFound if the blob does not hold the metric;
//     errs.ErrInvalidNumOfDataPoints if pointsPerBlob is below ExtractSingleBlob, the metric has no points,
//     an output blob would hold more than 65535 points,
//     the metric has more points than one call takes (math.MaxInt/16, which only a 32-bit platform can reach),
//     or the metric's records do not decode to its point count and end where its data ends;
//     errs.ErrInvalidExtractOption for a nil option, numeric encoder options, tags turned off over a blob with tags,
//     or a start time the header cannot store; otherwise the encoder's error for a blob it writes.
//     A blob written from the source's records is held to the size limits by its own size.
//
// Example:
//
//	out, err := textBlob.ExtractMetric(metricID, blob.ExtractSingleBlob)
//	if err != nil {
//	    return err
//	}
//	store.Put(metricID, out[0])
func (b TextBlob) ExtractMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	return extractTextMetric([]TextBlob{b}, setEntryResolver{metricID: metricID}, pointsPerBlob, opts)
}

// ExtractMetricByName writes the text metric with the given name as blobs that hold that metric alone.
//
// It is ExtractMetric for a metric name.
// The output is started by name and carries a metric names payload, as the text encoder writes one by default,
// unless the caller passes WithoutMetricNames.
//
// Parameters:
//   - metricName: The metric's name; a blob without a names payload matches it by its hash
//   - pointsPerBlob: Points per output blob, or ExtractSingleBlob
//   - opts: Text encoder options to change the output's settings, and the start time conversion
//
// Returns:
//   - [][]byte: The output blobs in the order of their points; nil on error
//   - error: As ExtractMetric
func (b TextBlob) ExtractMetricByName(metricName string, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	return extractTextMetric([]TextBlob{b}, setEntryResolver{metricName: metricName, byName: true}, pointsPerBlob, opts)
}

// ExtractTextMetric writes one text metric of the set as blobs that hold that metric alone,
// with the points divided among them as pointsPerBlob says.
//
// It is the text form of ExtractNumericMetric, and serves laying stored data out again.
// The output is encoded blobs, which DecodeBlobSet reads back in any order:
// the metric's timestamps, values and tags come back as AllTexts reads them from this set,
// nothing sorted or removed.
//
// Each output blob takes its settings from the earliest blob of the set with points of the metric:
// timestamp encoding, data compression and byte order.
// WithExtractTextEncoderOptions changes them.
// It has tags when any blob it was built from has them, and keeps them when they are all empty.
// Its start time is the first timestamp of its points (see WithExtractStartTime),
// moved one microsecond past the blob before it when it would not be later.
//
// An output blob that is exactly one blob's points of the metric, in the timestamp encoding and tag setting
// that blob has, and for raw timestamps in its byte order too,
// is written from the blob's records as they are where that is possible, and is encoded where it is not;
// which of the two wrote a blob is not part of the contract.
// With delta timestamps the first one is written again, as the difference from the new start time.
// ExtractPerSourceBlob gives every output blob such boundaries.
// The records are checked first, as for any output blob.
//
// The metric keeps the identity the set gives it:
// when any blob of the set holds it with a names payload, every output blob is started by that name.
// An output blob started by name carries a names payload unless the caller passes WithoutMetricNames.
// An ID that two names of the set share resolves to the first of them, as AllTexts does.
// Numeric blobs of the set are not read.
//
// Parameters:
//   - metricID: The metric's ID
//   - pointsPerBlob: Points per output blob (the last one holds what remains),
//     ExtractPerSourceBlob for one output blob per blob of the set with points of the metric,
//     or ExtractSingleBlob for one output blob
//   - opts: Text encoder options to change the output's settings, and the start time conversion
//
// Returns:
//   - [][]byte: The output blobs in the order of their points; nil on error
//   - error: errs.ErrMetricNotFound if no text blob of the set holds the metric;
//     errs.ErrInvalidNumOfDataPoints if pointsPerBlob is below ExtractSingleBlob, the metric has no points,
//     an output blob would hold more than 65535 points,
//     the metric has more points than one call takes (math.MaxInt/16, which only a 32-bit platform can reach),
//     or the metric's records do not decode to its point count and end where its data ends;
//     errs.ErrInvalidExtractOption for a nil option, numeric encoder options, tags turned off over a blob with tags,
//     or a start time the header cannot store; otherwise the encoder's error for a blob it writes.
//     A blob written from the source's records is held to the size limits by its own size.
//
// Example:
//
//	out, err := set.ExtractTextMetric(metricID, 500)
//	if err != nil {
//	    return err
//	}
//	for _, data := range out {
//	    store.Put(metricID, data)
//	}
func (bs BlobSet) ExtractTextMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	target, collided := bs.textIdentity.resolveID(metricID)
	r := setEntryResolver{metricID: metricID, target: target, collided: collided}

	return extractTextMetric(bs.textBlobs, r, pointsPerBlob, opts)
}

// ExtractTextMetricByName writes the text metric with the given name as blobs that hold that metric alone.
//
// It is ExtractTextMetric for a metric name, resolved as AllTextsByName resolves it.
// The output is started by name and carries a metric names payload, as the text encoder writes one by default,
// also when no blob of the set stores the name; pass WithoutMetricNames to leave it out.
//
// Parameters:
//   - metricName: The metric's name
//   - pointsPerBlob: Points per output blob, ExtractPerSourceBlob or ExtractSingleBlob
//   - opts: Text encoder options to change the output's settings, and the start time conversion
//
// Returns:
//   - [][]byte: The output blobs in the order of their points; nil on error
//   - error: As ExtractTextMetric
//
// Example:
//
//	out, err := set.ExtractTextMetricByName("job.state", 500)
func (bs BlobSet) ExtractTextMetricByName(metricName string, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	r := setEntryResolver{
		metricName:   metricName,
		byName:       true,
		skipStripped: bs.textIdentity.excludesStripped(metricName),
	}

	return extractTextMetric(bs.textBlobs, r, pointsPerBlob, opts)
}

// settings builds what the output blobs are written with: the earliest member's settings, then the caller's options.
// Tags are tried both ways before the caller's options, to learn what those options make of them.
func (src *textExtractSource) settings(cfg *extractConfig) (textExtractSettings, error) {
	base := src.members[0].blob

	withTags := func(seed bool) []TextEncoderOption {
		opts := make([]TextEncoderOption, 0, 4+len(cfg.textOpts))
		opts = append(opts,
			WithTextTimestampEncoding(base.tsEncType),
			WithTextDataCompression(base.timestampCompression()),
			WithTextTagsEnabled(seed),
		)
		if base.IsBigEndian() {
			opts = append(opts, WithTextBigEndian())
		}

		return append(opts, cfg.textOpts...)
	}
	set := textExtractSettings{tagged: withTags(true), untagged: withTags(false)}

	probe, err := NewTextEncoder(time.Time{}, set.tagged...)
	if err != nil {
		return textExtractSettings{}, err
	}
	// The probe encodes nothing: give back what it took from the pools, as finishing an encoder does.
	defer func() {
		pool.PutBlobBuffer(probe.buf)
		probe.buf = nil
		probe.dataEncoder.Reset()
	}()

	if src.tagged && !probe.header.Flag.HasTag() {
		return textExtractSettings{}, fmt.Errorf("%w: tags cannot be turned off, the source has them",
			errs.ErrInvalidExtractOption)
	}

	untagged := NewTextEncoderConfig(time.Time{})
	if err := options.Apply(untagged, set.untagged...); err != nil {
		return textExtractSettings{}, err
	}
	set.forcedTags = untagged.header.Flag.HasTag()

	// The probe starts the metric as every output blob will,
	// so that a name, an ID or an option the encoder refuses fails the call whichever way the blobs are written.
	if err := src.startMetric(probe, 1); err != nil {
		return textExtractSettings{}, err
	}
	set.probe = probe

	if src.hasName && !probe.omitMetricNames {
		set.names, err = ienc.EncodeMetricNames([]string{src.name}, probe.engine)
		if err != nil {
			return textExtractSettings{}, fmt.Errorf("failed to encode metric names: %w", err)
		}
	}

	return set, nil
}

// decode returns every point of the metric, each member's records checked before they are read:
// they must decode to the member's point count and end where its data ends, which is what Verify asks of them.
func (src *textExtractSource) decode() (textExtractPoints, error) {
	points := textExtractPoints{
		ts:   make([]int64, 0, src.total),
		vals: make([]string, 0, src.total),
	}
	if src.tagged {
		points.tags = make([]string, 0, src.total)
	}

	for i := range src.members {
		b, entry := src.members[i].blob, &src.members[i].entry
		if err := b.verifyEntry(entry); err != nil {
			return textExtractPoints{}, err
		}

		// verifyEntry has found the entry's range inside the payload.
		for _, dp := range b.allFromEntry(*entry) {
			points.ts = append(points.ts, dp.Ts)
			points.vals = append(points.vals, dp.Val)
			if points.tags != nil {
				points.tags = append(points.tags, dp.Tag)
			}
		}
	}

	return points, nil
}

// write writes one blob for each of sizes, the point counts that divide the decoded points in order.
// A blob that is exactly one member's points, in the timestamp encoding and tag setting that member has,
// is written from the member's records as they are; any other is encoded.
// As for a numeric metric, a blob the copy cannot write is encoded, and a copy that succeeds stands.
func (src *textExtractSource) write(
	cfg *extractConfig, set *textExtractSettings, sizes []int, points textExtractPoints,
) ([][]byte, error) {
	starts := extractStartTimes{convert: cfg.startTime}
	out := make([][]byte, 0, len(sizes))
	lo, member, memberLo := 0, 0, 0
	for _, n := range sizes {
		hi := lo + n
		// Move to the member that holds the blob's first point.
		for memberLo+src.counts[member] <= lo {
			memberLo += src.counts[member]
			member++
		}

		// The blob has tags when a member it takes points from has them.
		tags := set.forcedTags
		for k, end := member, memberLo; !tags && end < hi; k++ {
			tags = src.members[k].blob.HasTag()
			end += src.counts[k]
		}

		start, err := starts.next(points.ts[lo])
		if err != nil {
			return nil, err
		}

		var data []byte
		if !cfg.noCopy && memberLo == lo && src.counts[member] == n && set.copies(src.members[member].blob, tags) {
			// A copy that fails leaves data nil, for the encoder to write the blob.
			if data, err = set.copyBlob(start, &src.members[member]); err == nil && cfg.copied != nil {
				*cfg.copied++
			}
		}
		if data == nil {
			opts := set.untagged
			if tags {
				opts = set.tagged
			}
			data, err = src.encodeBlob(start, opts, points, lo, hi)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, data)
		lo = hi
	}

	return out, nil
}

// encodeBlob encodes points lo to hi as one output blob: the metric alone, started by its name when the source knows one.
func (src *textExtractSource) encodeBlob(
	start time.Time, opts []TextEncoderOption, points textExtractPoints, lo, hi int,
) ([]byte, error) {
	encoder, err := NewTextEncoder(start, opts...)
	if err != nil {
		return nil, err
	}
	if err := src.startMetric(encoder, hi-lo); err != nil {
		return nil, err
	}

	for i := lo; i < hi; i++ {
		tag := ""
		if points.tags != nil {
			tag = points.tags[i]
		}
		if err := encoder.AddDataPoint(points.ts[i], points.vals[i], tag); err != nil {
			return nil, err
		}
	}
	if err := encoder.EndMetric(); err != nil {
		return nil, err
	}

	return encoder.Finish()
}

// copies reports whether the records of b can stand in an output blob with the given tag setting as they are:
// the output's timestamp encoding and tag setting are b's, and for raw timestamps its byte order is too.
// A record of delta timestamps does not depend on the byte order, and compression lies outside the records.
func (set *textExtractSettings) copies(b *TextBlob, tags bool) bool {
	flag := set.probe.header.Flag
	if flag.GetTimestampEncoding() != b.tsEncType || tags != b.HasTag() {
		return false
	}

	return b.tsEncType != format.TypeRaw || flag.IsBigEndian() == b.IsBigEndian()
}

// copyBlob writes one output blob from the member's records as the source blob holds them.
// The caller has walked the records, which checks them, and found copies true of the member's blob.
//
// A delta timestamp is the difference from the timestamp before, and a metric's first one from the blob's start time,
// so with delta timestamps the first record's is written again against the output's start time; nothing after it changes.
// A raw timestamp is stored in full, and its records are copied whole.
// The blob is laid out as the text encoder lays out one metric:
// header, names payload, one index entry at offset zero, then the data.
func (set *textExtractSettings) copyBlob(start time.Time, m *textExtractMember) ([]byte, error) {
	b, probe, entry := m.blob, set.probe, &m.entry
	block, ok := safeSlice(b.dataPayload, int(entry.Offset), int(entry.Size))
	if !ok {
		return nil, errIncompleteColumn(entry.MetricID, "record", 0, int(entry.Count))
	}

	startMicro := start.UnixMicro()
	records := block
	if b.tsEncType == format.TypeDelta {
		delta, n := decodeVarint(block)
		if n == 0 {
			return nil, errIncompleteColumn(entry.MetricID, "record", 0, int(entry.Count))
		}
		records = make([]byte, 0, len(block)+binary.MaxVarintLen64)
		records = binary.AppendVarint(records, b.startTimeMicros+delta-startMicro)
		records = append(records, block[n:]...)
	}

	data := records
	if probe.dataCodec != nil {
		var err error
		if data, err = probe.dataCodec.Compress(records); err != nil {
			return nil, fmt.Errorf("failed to compress data: %w", err)
		}
	}

	// The header stores the size of the records before compression in 32 bits, as it does every offset.
	if _, err := copiedBlobSize(len(records)); err != nil {
		return nil, err
	}
	blobSize, err := copiedBlobSize(section.HeaderSize, len(set.names), section.TextIndexEntrySize, len(data))
	if err != nil {
		return nil, err
	}

	header := *probe.header
	header.StartTime = startMicro
	header.MetricCount = 1
	header.DataSize = uint32(len(records)) //nolint:gosec // copiedBlobSize above caps it at uint32
	header.Flag.WithoutTag()
	if b.HasTag() {
		header.Flag.WithTag()
	}
	if len(set.names) > 0 {
		header.Flag.SetHasMetricNames(true)
	}
	header.IndexOffset = uint32(section.HeaderSize + len(set.names)) //nolint:gosec // copiedBlobSize above caps every offset at uint32
	header.DataOffset = header.IndexOffset + section.TextIndexEntrySize

	out := make([]byte, blobSize)
	offset := copy(out, header.Bytes())
	offset += copy(out[offset:], set.names)

	written := section.TextIndexEntry{MetricID: probe.curMetricID, Count: entry.Count}
	if err := written.WriteToSlice(out[offset:], probe.engine); err != nil {
		return nil, fmt.Errorf("failed to write index entry: %w", err)
	}
	offset += section.TextIndexEntrySize
	copy(out[offset:], data)

	return out, nil
}
