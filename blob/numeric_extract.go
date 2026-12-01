package blob

import (
	"fmt"
	"slices"
	"time"

	"github.com/arloliu/mebo/errs"
	ienc "github.com/arloliu/mebo/internal/encoding"
	"github.com/arloliu/mebo/internal/hash"
	"github.com/arloliu/mebo/internal/options"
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

// numericExtractSettings is what every output blob of one extraction is encoded with.
type numericExtractSettings struct {
	opts      []NumericEncoderOption // the source's settings, then the caller's
	maxPoints int                    // the most points one metric of one blob may hold under opts
	tags      bool                   // whether the output blobs are encoded with tags
}

// extractNumericMetric writes the metric r resolves in blobs as single-metric blobs.
// It decodes every point and encodes each output blob with a new encoder.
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
	if largest := slices.Max(sizes); largest > set.maxPoints {
		return nil, fmt.Errorf("%w: an output blob of %d points exceeds the %d its settings allow",
			errs.ErrInvalidNumOfDataPoints, largest, set.maxPoints)
	}

	cols, err := src.decode()
	if err != nil {
		return nil, err
	}

	return src.encode(set, sizes, cols, &extractStartTimes{convert: cfg.startTime})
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
//     or a start time the header cannot store; otherwise the encoder's error
//
// Example:
//
//	out, err := numericBlob.ExtractMetric(metricID, blob.ExtractSingleBlob)
//	if err != nil {
//	    return err
//	}
//	store.Put(metricID, out[0])
func (b NumericBlob) ExtractMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error) {
	blobs := [1]NumericBlob{b}

	return extractNumericMetric(blobs[:], setEntryResolver{metricID: metricID}, pointsPerBlob, opts)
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
	blobs := [1]NumericBlob{b}

	return extractNumericMetric(blobs[:], setEntryResolver{metricName: metricName, byName: true}, pointsPerBlob, opts)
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
//     or a start time the header cannot store; otherwise the encoder's error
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

	probe := NewNumericEncoderConfig(time.Time{})
	if err := options.Apply(probe, opts...); err != nil {
		return numericExtractSettings{}, err
	}

	tags := probe.header.Flag.HasTag()
	if src.tagged && !tags {
		return numericExtractSettings{}, fmt.Errorf("%w: tags cannot be turned off, the source has them",
			errs.ErrInvalidExtractOption)
	}

	return numericExtractSettings{
		opts:      opts,
		maxPoints: (&NumericEncoder{NumericEncoderConfig: probe}).MaxDataPoints(),
		tags:      tags,
	}, nil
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

// encode writes one blob for each of sizes, the point counts that divide the decoded columns in order.
func (src *numericExtractSource) encode(
	set numericExtractSettings, sizes []int, cols numericExtractColumns, starts *extractStartTimes,
) ([][]byte, error) {
	out := make([][]byte, 0, len(sizes))
	lo := 0
	for _, n := range sizes {
		hi := lo + n
		start, err := starts.next(cols.ts[lo])
		if err != nil {
			return nil, err
		}

		var blobTags []string
		if cols.tags != nil && set.tags {
			blobTags = cols.tags[lo:hi]
		}
		data, err := src.encodeBlob(start, set.opts, cols.ts[lo:hi], cols.vals[lo:hi], blobTags)
		if err != nil {
			return nil, err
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

	if src.hasName {
		err = encoder.StartMetricName(src.name, len(ts))
	} else {
		err = encoder.StartMetricID(src.id, len(ts))
	}
	if err != nil {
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
