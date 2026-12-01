package blob

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/arloliu/mebo/errs"
	ienc "github.com/arloliu/mebo/internal/encoding"
	"github.com/arloliu/mebo/internal/hash"
	"github.com/arloliu/mebo/section"
)

// numericExtractMember is the share one source blob has of the metric being extracted.
type numericExtractMember struct {
	blob  *NumericBlob
	entry section.NumericIndexEntry
}

// numericExtractSource is one metric as resolved over the blobs it is extracted from.
//
// Three sets of blobs decide three things, and are kept apart:
// every blob that holds the metric decides its identity (name, named),
// the blobs with points of it decide the settings and give the points (members),
// and tags are on when any of those has them (tagged).
type numericExtractSource struct {
	members []numericExtractMember // the blobs with points of the metric, in the source's order
	counts  []int                  // the point count of each member
	name    string                 // the metric's name, when hasName
	id      uint64                 // the metric's ID
	hasName bool                   // the source knows the metric's name; a name can be empty in a blob another writer made
	named   bool                   // some blob that holds the metric carries a names payload
	tagged  bool                   // some member has tags
	total   int                    // the points of all members
}

// numericExtractColumns holds every point of the metric, member after member.
type numericExtractColumns struct {
	ts   []int64
	vals []float64
	tags []string // nil when no member has tags; otherwise a member without them gives empty tags
}

// numericExtractSettings is what every output blob of one extraction is written with.
type numericExtractSettings struct {
	opts []NumericEncoderOption // the source's settings, then the caller's
	// probe is an encoder with those options and the metric started as every output blob starts it.
	// A copied blob takes its header, byte order, codecs and metric ID from it.
	probe *NumericEncoder
	names []byte // the names payload of an output blob, nil when it carries none
}

// extractNumericMetric writes the metric r resolves in blobs as single-metric blobs.
// It decodes every point, which checks the source's columns, and then writes each output blob:
// by copying the columns of the source blob it coincides with, or by encoding its points with a new encoder.
func extractNumericMetric(blobs []NumericBlob, r setEntryResolver, pointsPerBlob int, opts []ExtractOption) ([][]byte, error) {
	cfg, err := newExtractConfig(opts)
	if err != nil {
		return nil, err
	}
	if len(cfg.textOpts) > 0 {
		return nil, fmt.Errorf("%w: text encoder options given for a numeric metric", errs.ErrInvalidExtractOption)
	}

	src, err := resolveNumericExtractSource(blobs, r)
	if err != nil {
		return nil, err
	}

	sizes, err := extractChunkSizes(pointsPerBlob, src.counts, src.total)
	if err != nil {
		return nil, err
	}

	set, err := src.settings(cfg)
	if err != nil {
		return nil, err
	}
	if largest, limit := slices.Max(sizes), set.probe.MaxDataPoints(); largest > limit {
		return nil, fmt.Errorf("%w: an output blob of %d points exceeds the %d its settings allow",
			errs.ErrInvalidNumOfDataPoints, largest, limit)
	}

	cols, err := src.decode()
	if err != nil {
		return nil, err
	}

	return src.write(cfg, &set, sizes, cols)
}

// resolveNumericExtractSource finds the metric in every blob, as the set's readers resolve it.
// A blob that holds the metric without points still counts for the metric's identity, and gives no points.
func resolveNumericExtractSource(blobs []NumericBlob, r setEntryResolver) (numericExtractSource, error) {
	src := numericExtractSource{
		members: make([]numericExtractMember, 0, len(blobs)),
		counts:  make([]int, 0, len(blobs)),
		name:    r.metricName,
		id:      r.metricID,
		hasName: r.byName,
	}
	if r.byName {
		src.id = hash.ID(r.metricName)
	} else if r.collided {
		src.name, src.hasName = r.target, true
	}

	found := false
	for i := range blobs {
		b := &blobs[i]
		entry := r.entry(b)
		if entry == nil {
			continue
		}
		found = true

		if b.index.names != nil {
			src.named = true
			if !src.hasName {
				// An ID no two names of the source collide on: entry is the first with the ID, and so is the ordinal.
				if ord, ok := b.index.getOrdinal(src.id); ok {
					src.name, src.hasName = b.index.names[ord], true
				}
			}
		}
		if entry.Count == 0 {
			continue
		}

		src.members = append(src.members, numericExtractMember{blob: b, entry: *entry})
		src.counts = append(src.counts, entry.Count)
		src.tagged = src.tagged || b.HasTag()
	}

	switch {
	case !found && r.byName:
		return src, fmt.Errorf("%w: numeric metric %q", errs.ErrMetricNotFound, r.metricName)
	case !found:
		return src, fmt.Errorf("%w: numeric metric ID %d", errs.ErrMetricNotFound, r.metricID)
	case len(src.members) == 0:
		return src, fmt.Errorf("%w: metric ID %d holds no points", errs.ErrInvalidNumOfDataPoints, src.id)
	}

	var err error
	src.total, err = extractTotal(src.counts)

	return src, err
}

// ExtractMetric writes one metric of the blob as blobs that hold that metric alone.
//
// The output is encoded blobs, which DecodeBlobSet reads back in any order:
// the metric's timestamps, values and tags come back in the order the blob has them, nothing sorted or removed.
// Each output blob takes the blob's encodings, compression, byte order and layout,
// and the first timestamp of its points as its start time (see WithExtractStartTime).
//
// With the blob's own encodings and byte order and all the metric's points in one output blob,
// the columns are copied as they are, without encoding a point; see BlobSet.ExtractNumericMetric.
//
// An ID that two names of the blob share resolves to the first entry in index order, as Metric does.
//
// Parameters:
//   - metricID: The metric's ID
//   - pointsPerBlob: Points per output blob, or ExtractSingleBlob;
//     ExtractPerSourceBlob gives the same single blob here
//   - opts: Encoder options to change the output's settings, and the start time conversion
//
// Returns:
//   - [][]byte: The output blobs in the order of their points; nil on error
//   - error: errs.ErrMetricNotFound if the blob does not hold the metric;
//     errs.ErrInvalidNumOfDataPoints if pointsPerBlob is below ExtractSingleBlob, the metric has no points,
//     an output blob would hold more points than its settings allow (MaxDataPoints),
//     or a column of the metric does not decode to its point count;
//     errs.ErrInvalidExtractOption for a nil option, text encoder options, tags turned off over a blob with tags,
//     or a start time the header cannot store; otherwise the encoder's error for a blob it writes.
//     A blob written from the source's columns is held to the size limits by its own size.
//
// Example:
//
//	out, err := numericBlob.ExtractMetric(metricID, blob.ExtractSingleBlob)
//	if err != nil {
//	    return err
//	}
//	store.Put(metricID, out[0])
func (b NumericBlob) ExtractMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	return extractNumericMetric([]NumericBlob{b}, setEntryResolver{metricID: metricID}, pointsPerBlob, opts)
}

// ExtractMetricByName writes the metric with the given name as blobs that hold that metric alone.
//
// It is ExtractMetric for a metric name.
// The output is started by name,
// and carries a metric names payload when the blob does or the caller passes WithMetricNames.
//
// Parameters:
//   - metricName: The metric's name; a blob without a names payload matches it by its hash
//   - pointsPerBlob: Points per output blob, or ExtractSingleBlob
//   - opts: Encoder options to change the output's settings, and the start time conversion
//
// Returns:
//   - [][]byte: The output blobs in the order of their points; nil on error
//   - error: As ExtractMetric
func (b NumericBlob) ExtractMetricByName(metricName string, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	return extractNumericMetric([]NumericBlob{b}, setEntryResolver{metricName: metricName, byName: true}, pointsPerBlob, opts)
}

// ExtractNumericMetric writes one numeric metric of the set as blobs that hold that metric alone,
// with the points divided among them as pointsPerBlob says.
//
// It serves laying stored data out again, such as many small blobs into fewer large ones.
// The output is encoded blobs, which DecodeBlobSet reads back in any order:
// the metric's timestamps, values and tags come back as NumericMetric reads them from this set,
// nothing sorted or removed.
//
// Each output blob takes its settings from the earliest blob of the set with points of the metric:
// encodings, compression, byte order and layout.
// WithExtractEncoderOptions changes them.
// It has tags when any blob it was built from has them.
// Its start time is the first timestamp of its points (see WithExtractStartTime),
// moved one microsecond past the blob before it when it would not be later.
//
// An output blob that is exactly one blob's points of the metric, in the encodings and byte order that blob has,
// is written from the blob's columns as they are, without encoding a point.
// ExtractPerSourceBlob gives every output blob such boundaries,
// so it copies each blob whose encodings and byte order are the output's.
// The columns are checked first, as for any output blob.
// Such a blob keeps the tag column of a source blob that has tags, also when the metric's own tags are all empty,
// where an encoded blob leaves the column out; a reader gets the same points from either.
//
// The metric keeps the identity the set gives it:
// when any blob of the set holds it with a names payload, every output blob is started by that name and carries it.
// An ID that two names of the set share resolves to the first of them, as NumericMetric does.
// Text blobs of the set are not read.
//
// Parameters:
//   - metricID: The metric's ID
//   - pointsPerBlob: Points per output blob (the last one holds what remains),
//     ExtractPerSourceBlob for one output blob per blob of the set with points of the metric,
//     or ExtractSingleBlob for one output blob
//   - opts: Encoder options to change the output's settings, and the start time conversion
//
// Returns:
//   - [][]byte: The output blobs in the order of their points; nil on error
//   - error: errs.ErrMetricNotFound if no numeric blob of the set holds the metric;
//     errs.ErrInvalidNumOfDataPoints if pointsPerBlob is below ExtractSingleBlob, the metric has no points,
//     an output blob would hold more points than its settings allow (MaxDataPoints),
//     or a column of the metric does not decode to its point count;
//     errs.ErrInvalidExtractOption for a nil option, text encoder options, tags turned off over a blob with tags,
//     or a start time the header cannot store; otherwise the encoder's error for a blob it writes.
//     A blob written from the source's columns is held to the size limits by its own size,
//     so it can be written where the encoder's larger rendering of the same points would be refused.
//
// Example:
//
//	// Lay 30-point blobs out again as 200-point blobs.
//	set, err := blob.DecodeBlobSet(stored...)
//	if err != nil {
//	    return err
//	}
//	out, err := set.ExtractNumericMetric(metricID, 200)
//	if err != nil {
//	    return err
//	}
//	for _, data := range out {
//	    store.Put(metricID, data)
//	}
func (bs BlobSet) ExtractNumericMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	target, collided := bs.numericIdentity.resolveID(metricID)
	r := setEntryResolver{metricID: metricID, target: target, collided: collided}

	return extractNumericMetric(bs.numericBlobs, r, pointsPerBlob, opts)
}

// ExtractNumericMetricByName writes the numeric metric with the given name as blobs that hold that metric alone.
//
// It is ExtractNumericMetric for a metric name, resolved as NumericMetricByName resolves it.
// The output is started by name,
// and carries a metric names payload when any blob of the set that holds the metric does
// or the caller passes WithMetricNames.
//
// Parameters:
//   - metricName: The metric's name
//   - pointsPerBlob: Points per output blob, ExtractPerSourceBlob or ExtractSingleBlob
//   - opts: Encoder options to change the output's settings, and the start time conversion
//
// Returns:
//   - [][]byte: The output blobs in the order of their points; nil on error
//   - error: As ExtractNumericMetric
//
// Example:
//
//	out, err := set.ExtractNumericMetricByName("cpu.usage", 200)
func (bs BlobSet) ExtractNumericMetricByName(metricName string, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	r := setEntryResolver{
		metricName:   metricName,
		byName:       true,
		skipStripped: bs.numericIdentity.excludesStripped(metricName),
	}

	return extractNumericMetric(bs.numericBlobs, r, pointsPerBlob, opts)
}

// decodeInto decodes the member's columns into ts, vals and tags, each as long as the member's point count.
// tags is nil when the extraction reads no tags; a member without tags leaves it as it is.
// A column must decode to the point count exactly, which is what Verify asks of it and with the same loops.
func (m *numericExtractMember) decodeInto(ts []int64, vals []float64, tags []string) error {
	b, entry := m.blob, m.entry
	count := entry.Count

	// A column may yield more than the count, as a shared timestamp group of another length does: count it, keep the count.
	n := b.forEachTimestampsFromEntry(entry, 0, func(i int, v int64) bool {
		if i < count {
			ts[i] = v
		}

		return true
	})
	if n != count {
		return errIncompleteColumn(entry.MetricID, "timestamp", n, count)
	}

	n = b.forEachValuesFromEntry(entry, 0, func(i int, v float64) bool {
		if i < count {
			vals[i] = v
		}

		return true
	})
	if n != count {
		return errIncompleteColumn(entry.MetricID, "value", n, count)
	}

	if tags == nil || !b.HasTag() {
		return nil
	}

	n = 0
	if tagBytes, ok := safeSlice(b.tagPayload, entry.TagOffset, entry.TagLength); ok {
		n = ienc.NewTagDecoder(b.Engine()).DecodeInto(tagBytes, tags)
	}
	if n != count {
		return errIncompleteColumn(entry.MetricID, "tag", n, count)
	}

	return nil
}

// settings builds what the output blobs are encoded with: the earliest member's settings, then the caller's options.
// Tags start from whether any member has them, so that an option which turns them off over tagged points is found.
func (src *numericExtractSource) settings(cfg *extractConfig) (numericExtractSettings, error) {
	base := src.members[0].blob

	opts := make([]NumericEncoderOption, 0, 8+len(cfg.numericOpts))
	opts = append(opts,
		WithTimestampEncoding(base.tsEncType),
		WithValueEncoding(base.valEncType),
		WithTimestampCompression(base.timestampCompression()),
		WithValueCompression(base.valueCompression()),
		WithTagsEnabled(src.tagged),
	)
	if base.IsBigEndian() {
		opts = append(opts, WithBigEndian())
	}
	if base.IsV2Layout() {
		opts = append(opts, WithBlobLayoutV2())
	}
	opts = append(opts, cfg.numericOpts...)
	if src.hasName && src.named {
		// The source knows the name from a names payload: no option of the caller's can remove it.
		opts = append(opts, WithMetricNames())
	}

	probe, err := NewNumericEncoder(time.Time{}, opts...)
	if err != nil {
		return numericExtractSettings{}, err
	}
	// The probe encodes nothing: give back what its codecs took from the pools.
	defer probe.tsEncoder.Finish()
	defer probe.valEncoder.Finish()
	defer probe.tagEncoder.Finish()

	if src.tagged && !probe.header.Flag.HasTag() {
		return numericExtractSettings{}, fmt.Errorf("%w: tags cannot be turned off, the source has them",
			errs.ErrInvalidExtractOption)
	}

	// The probe starts the metric as every output blob will,
	// so that a name, an ID or an option the encoder refuses fails the call whichever way the blobs are written.
	if err := src.startMetric(probe, 1); err != nil {
		return numericExtractSettings{}, err
	}

	set := numericExtractSettings{opts: opts, probe: probe}
	if src.hasName && probe.namesPayloadRequired() {
		set.names, err = ienc.EncodeMetricNames([]string{src.name}, probe.engine)
		if err != nil {
			return numericExtractSettings{}, fmt.Errorf("failed to encode metric names: %w", err)
		}
	}

	return set, nil
}

// startMetric starts the metric on encoder with n points, by its name when the source knows one.
func (src *numericExtractSource) startMetric(encoder *NumericEncoder, n int) error {
	if src.hasName {
		return encoder.StartMetricName(src.name, n)
	}

	return encoder.StartMetricID(src.id, n)
}

// decode returns every point of the metric, each member's columns checked as it is read.
func (src *numericExtractSource) decode() (numericExtractColumns, error) {
	cols := numericExtractColumns{
		ts:   make([]int64, src.total),
		vals: make([]float64, src.total),
	}
	if src.tagged {
		cols.tags = make([]string, src.total)
	}

	lo := 0
	for i := range src.members {
		hi := lo + src.counts[i]
		var memberTags []string
		if cols.tags != nil {
			memberTags = cols.tags[lo:hi]
		}
		if err := src.members[i].decodeInto(cols.ts[lo:hi], cols.vals[lo:hi], memberTags); err != nil {
			return numericExtractColumns{}, err
		}
		lo = hi
	}

	return cols, nil
}

// write writes one blob for each of sizes, the point counts that divide the decoded columns in order.
// A blob that is exactly one member's points, in the encodings and byte order that member has,
// is written from the member's columns as they are; any other is encoded.
//
// The copy is a faster way to the blob the encoder writes, and never the reason a call fails:
// a blob it cannot write is encoded, and the encoder's result, or its error, is the call's.
// A column's range may hold bytes past the last point, which the copy would carry
// and which can make a payload too large to compress where the encoded points are not.
// The reverse is allowed: a copy that succeeds stands, also where this encoder would write the same points larger
// and pass a size limit, because the limits are on the blob written.
func (src *numericExtractSource) write(
	cfg *extractConfig, set *numericExtractSettings, sizes []int, cols numericExtractColumns,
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

		start, err := starts.next(cols.ts[lo])
		if err != nil {
			return nil, err
		}

		var data []byte
		if !cfg.noCopy && memberLo == lo && src.counts[member] == n && set.copies(src.members[member].blob) {
			// A copy that fails leaves data nil, for the encoder to write the blob.
			if data, err = set.copyBlob(start, &src.members[member]); err == nil && cfg.copied != nil {
				*cfg.copied++
			}
		}
		if data == nil {
			var blobTags []string
			if cols.tags != nil {
				blobTags = cols.tags[lo:hi]
			}
			data, err = src.encodeBlob(start, set.opts, cols.ts[lo:hi], cols.vals[lo:hi], blobTags)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, data)
		lo = hi
	}

	return out, nil
}

// encodeBlob encodes one output blob: the metric alone, started by its name when the source knows one.
func (src *numericExtractSource) encodeBlob(
	start time.Time, opts []NumericEncoderOption, ts []int64, vals []float64, tags []string,
) ([]byte, error) {
	encoder, err := NewNumericEncoder(start, opts...)
	if err != nil {
		return nil, err
	}

	if err := src.startMetric(encoder, len(ts)); err != nil {
		return nil, err
	}

	if err := encoder.AddDataPoints(ts, vals, tags); err != nil {
		return nil, err
	}
	if err := encoder.EndMetric(); err != nil {
		return nil, err
	}

	return encoder.Finish()
}

// copies reports whether a whole column of b can stand in an output blob as it is:
// the output's timestamp encoding, value encoding and byte order are b's.
// Compression and layout may differ, as both lie outside a column.
func (set *numericExtractSettings) copies(b *NumericBlob) bool {
	flag := set.probe.header.Flag

	return flag.TimestampEncoding() == b.tsEncType &&
		flag.ValueEncoding() == b.valEncType &&
		flag.IsBigEndian() == b.IsBigEndian()
}

// copyBlob writes one output blob from the member's columns as the source blob holds them, without encoding a point.
// The caller has decoded the columns, which checks them, and found copies true of the member's blob.
//
// The blob is laid out as the encoder lays out one metric:
// header, names payload, one index entry at offset zero, then the timestamp, value and tag payloads.
// It keeps the tag column of a blob that has tags, also when the metric's tags are all empty,
// which the encoder would leave out: the bytes differ there and a reader gets the same.
func (set *numericExtractSettings) copyBlob(start time.Time, m *numericExtractMember) ([]byte, error) {
	b, probe, entry := m.blob, set.probe, &m.entry

	tsRaw, tsOK := safeSlice(b.tsPayload, entry.TimestampOffset, entry.TimestampLength)
	valRaw, valOK := safeSlice(b.valPayload, entry.ValueOffset, entry.ValueLength)
	tagRaw, tagOK := []byte(nil), true
	if b.HasTag() {
		tagRaw, tagOK = safeSlice(b.tagPayload, entry.TagOffset, entry.TagLength)
	}
	if !tsOK || !valOK || !tagOK {
		// A metric that shares its timestamps is read from the group, which leaves its own range unread until here.
		return nil, errIncompleteColumn(entry.MetricID, "copied", 0, entry.Count)
	}

	header := *probe.header
	header.StartTime = start.UnixMicro()
	header.MetricCount = 1
	header.Flag.WithoutTag()
	if b.HasTag() {
		header.Flag.WithTag()
	}

	// The one entry sits at offset zero, so only its count can ask for the extended form.
	entrySize := section.NumericIndexEntrySize
	if probe.layoutVersion >= 2 {
		magic := uint16(section.MagicNumericV2Opt)
		if entry.Count > math.MaxUint16 {
			magic, entrySize = section.MagicNumericV2ExtOpt, section.NumericExtIndexEntrySize
		}
		header.Flag.Options = (header.Flag.Options &^ section.MagicNumberMask) | magic
	}

	tsPayload, err := probe.tsCodec.Compress(tsRaw)
	if err != nil {
		return nil, fmt.Errorf("failed to compress timestamp payload: %w", err)
	}
	valPayload, err := probe.valCodec.Compress(valRaw)
	if err != nil {
		return nil, fmt.Errorf("failed to compress value payload: %w", err)
	}
	var tagPayload []byte
	if b.HasTag() {
		tagPayload, err = probe.tagCodec.Compress(tagRaw)
		if err != nil {
			return nil, fmt.Errorf("failed to compress tag payload: %w", err)
		}
	}

	blobSize, err := copiedBlobSize(section.HeaderSize, len(set.names), entrySize, len(tsPayload), len(valPayload), len(tagPayload))
	if err != nil {
		return nil, err
	}

	if len(set.names) > 0 {
		header.Flag.SetHasMetricNames(true)
		header.IndexOffset = uint32(section.HeaderSize + len(set.names)) //nolint:gosec // copiedBlobSize above caps every offset at uint32
	}
	header.TimestampPayloadOffset = header.IndexOffset + uint32(entrySize)
	header.ValuePayloadOffset = header.TimestampPayloadOffset + uint32(len(tsPayload)) //nolint:gosec // copiedBlobSize above caps every offset at uint32
	header.TagPayloadOffset = header.ValuePayloadOffset + uint32(len(valPayload))      //nolint:gosec // copiedBlobSize above caps every offset at uint32

	out := make([]byte, blobSize)
	offset := copy(out, header.Bytes())
	offset += copy(out[offset:], set.names)

	written := section.NewNumericIndexEntry(probe.curMetricID, entry.Count)
	if entrySize == section.NumericExtIndexEntrySize {
		written.WriteToSlice32(out, offset, probe.engine)
	} else {
		written.WriteToSlice(out, offset, probe.engine)
	}
	offset += entrySize

	offset += copy(out[offset:], tsPayload)
	offset += copy(out[offset:], valPayload)
	copy(out[offset:], tagPayload)

	return out, nil
}
