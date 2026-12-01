package blob

import (
	"fmt"
	"math"
	"runtime"
	"time"

	"github.com/arloliu/mebo/errs"
	"github.com/arloliu/mebo/internal/hash"
	"github.com/arloliu/mebo/internal/options"
)

// The values of an extraction's pointsPerBlob that are not a point count.
const (
	// ExtractPerSourceBlob writes one output blob for each source blob that holds points of the metric.
	ExtractPerSourceBlob = 0
	// ExtractSingleBlob writes every point of the metric into one output blob.
	ExtractSingleBlob = -1
)

// extractMaxPoints is the most points of one metric a single extraction takes.
// A call holds every point decoded, in columns of up to 16 bytes a point, and their size in bytes must fit an int.
// Only a 32-bit platform can reach it, with 2²⁷ points.
//
// shortcut: every point is decoded before any is encoded; decode per output blob if a caller needs more than this.
const extractMaxPoints = math.MaxInt / 16

// ExtractOption configures the extraction of one metric into single-metric blobs,
// such as BlobSet.ExtractNumericMetric.
type ExtractOption = options.Option[*extractConfig]

// extractConfig collects what the options of one extraction ask for.
type extractConfig struct {
	numericOpts []NumericEncoderOption
	textOpts    []TextEncoderOption
	// startTime turns the first timestamp of an output blob into the blob's start time; nil means time.UnixMicro.
	startTime func(firstTimestamp int64) time.Time

	// For tests, which no exported option sets:
	// noCopy encodes every output blob, also where a column could be copied, and copied counts the blobs that were copied.
	noCopy bool
	copied *int
}

// extractSource is one metric as resolved over the blobs it is extracted from.
//
// Three sets of blobs decide three things, and are kept apart:
// every blob that holds the metric decides its identity (name, named), also one that holds it without points,
// the blobs with points of it decide the settings and give the points (the members, which each kind keeps),
// and tags are on when any of those has them (tagged).
type extractSource struct {
	name    string // the metric's name, when hasName
	id      uint64 // the metric's ID
	hasName bool   // the source knows the metric's name; a name can be empty in a blob another writer made
	named   bool   // some blob that holds the metric carries a names payload
	counts  []int  // the point count of each member
	tagged  bool   // some member has tags
	total   int    // the points of all members
}

// extractStartTimes gives the output blobs of one extraction their start times, each later than the one before.
type extractStartTimes struct {
	convert func(firstTimestamp int64) time.Time
	prev    int64
	started bool
}

// WithExtractEncoderOptions applies numeric encoder options on top of the settings an extraction takes from its source.
//
// The options are applied in the order given, after the source's settings, and the last setting wins.
// Two settings are not the caller's to remove:
// tags cannot be turned off over a source that has them, and a metric name the source knows is kept.
// An extraction of a text metric rejects numeric encoder options.
//
// Parameters:
//   - opts: Numeric encoder options, none of them nil
//
// Returns:
//   - ExtractOption: An option that fails the extraction with errs.ErrInvalidExtractOption if any of opts is nil
//
// Example:
//
//	out, err := set.ExtractNumericMetric(id, 200,
//	    blob.WithExtractEncoderOptions(blob.WithValueEncoding(format.TypeALP)))
func WithExtractEncoderOptions(opts ...NumericEncoderOption) ExtractOption {
	return options.New(func(cfg *extractConfig) error {
		scratch := NewNumericEncoderConfig(time.Time{})
		for i, opt := range opts {
			if appliesNil(scratch, opt) {
				return fmt.Errorf("%w: numeric encoder option %d is nil", errs.ErrInvalidExtractOption, i)
			}
		}
		cfg.numericOpts = append(cfg.numericOpts, opts...)

		return nil
	})
}

// WithExtractTextEncoderOptions applies text encoder options on top of the settings an extraction takes from its source.
//
// It is the text counterpart of WithExtractEncoderOptions and follows the same order.
// An extraction of a numeric metric rejects text encoder options.
//
// Parameters:
//   - opts: Text encoder options, none of them nil
//
// Returns:
//   - ExtractOption: An option that fails the extraction with errs.ErrInvalidExtractOption if any of opts is nil
func WithExtractTextEncoderOptions(opts ...TextEncoderOption) ExtractOption {
	return options.New(func(cfg *extractConfig) error {
		scratch := NewTextEncoderConfig(time.Time{})
		for i, opt := range opts {
			if appliesNil(scratch, opt) {
				return fmt.Errorf("%w: text encoder option %d is nil", errs.ErrInvalidExtractOption, i)
			}
		}
		cfg.textOpts = append(cfg.textOpts, opts...)

		return nil
	})
}

// WithExtractStartTime sets how the first timestamp of an output blob becomes the blob's start time.
//
// A blob header stores its start time as Unix microseconds, while a point's timestamp is in a unit the caller chose.
// The default reads the timestamp as Unix microseconds (time.UnixMicro);
// pass the conversion that fits the unit of the data, such as time.UnixMilli.
//
// Parameters:
//   - fn: The conversion; its result must be a time the header can store
//
// Returns:
//   - ExtractOption: An option that fails the extraction with errs.ErrInvalidExtractOption if fn is nil
//
// Example:
//
//	out, err := set.ExtractNumericMetric(id, 200, blob.WithExtractStartTime(time.UnixMilli))
func WithExtractStartTime(fn func(firstTimestamp int64) time.Time) ExtractOption {
	return options.New(func(cfg *extractConfig) error {
		if fn == nil {
			return fmt.Errorf("%w: start time function is nil", errs.ErrInvalidExtractOption)
		}
		cfg.startTime = fn

		return nil
	})
}

// newExtractConfig applies opts in order, after finding any nil among them.
func newExtractConfig(opts []ExtractOption) (*extractConfig, error) {
	scratch := &extractConfig{}
	for i, opt := range opts {
		if appliesNil(scratch, opt) {
			return nil, fmt.Errorf("%w: option %d is nil", errs.ErrInvalidExtractOption, i)
		}
	}

	cfg := &extractConfig{}
	if err := options.Apply(cfg, opts...); err != nil {
		return nil, err
	}

	return cfg, nil
}

// appliesNil reports whether applying opt dereferences a nil:
// opt is a nil interface, a nil pointer, or a caller's own type that stands in for an option by embedding one that is.
// It applies opt to target to find out, so that the language decides which embedded option such a type stands for.
// target is a scratch value, and an error the option returns is left for the real application to report.
// No code of the caller's runs here, as only the options package has an option's method.
func appliesNil[T any](target T, opt options.Option[T]) (isNil bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(runtime.Error); !ok {
				panic(r)
			}
			isNil = true
		}
	}()
	_ = options.Apply(target, opt)

	return false
}

// extractEntry returns the index entry of the metric r resolves in one blob's index, as the set's readers find it,
// or nil when the blob does not hold the metric.
func extractEntry[T indexEntry](m *indexMaps[T], r setEntryResolver) *T {
	if r.byName {
		return m.entryForName(r.metricName, r.skipStripped)
	}

	return m.entryFor(r.metricID, r.target, r.collided)
}

// resolveExtractSource finds the metric r resolves in each of n blobs of one kind, in order,
// and calls member for every blob that has points of it, which reports whether that blob has tags.
// A blob that holds the metric without points still counts for the metric's identity, and gives no points.
func resolveExtractSource[T indexEntry](
	n int, index func(i int) *indexMaps[T], r setEntryResolver, kind string, member func(i int, entry *T) bool,
) (extractSource, error) {
	src := extractSource{name: r.metricName, id: r.metricID, hasName: r.byName, counts: make([]int, 0, n)}
	if r.byName {
		src.id = hash.ID(r.metricName)
	} else if r.collided {
		src.name, src.hasName = r.target, true
	}

	found := false
	for i := range n {
		m := index(i)
		entry := extractEntry(m, r)
		if entry == nil {
			continue
		}
		found = true

		if m.names != nil {
			src.named = true
			if !src.hasName {
				// An ID no two names of the source collide on: entry is the first with the ID, and so is the ordinal.
				if ord, ok := m.getOrdinal(src.id); ok {
					src.name, src.hasName = m.names[ord], true
				}
			}
		}
		count := int((*entry).GetCount())
		if count == 0 {
			continue
		}
		src.counts = append(src.counts, count)
		src.tagged = member(i, entry) || src.tagged
	}

	switch {
	case !found && r.byName:
		return src, fmt.Errorf("%w: %s metric %q", errs.ErrMetricNotFound, kind, r.metricName)
	case !found:
		return src, fmt.Errorf("%w: %s metric ID %d", errs.ErrMetricNotFound, kind, r.metricID)
	case len(src.counts) == 0:
		return src, fmt.Errorf("%w: metric ID %d holds no points", errs.ErrInvalidNumOfDataPoints, src.id)
	}

	var err error
	src.total, err = extractTotal(src.counts)

	return src, err
}

// extractTotal returns the sum of the members' point counts, or an error when it exceeds extractMaxPoints,
// which many large members reach on a 32-bit platform.
func extractTotal(members []int) (int, error) {
	total := 0
	for _, n := range members {
		if n > extractMaxPoints-total {
			return 0, fmt.Errorf("%w: the metric's points exceed the %d one call takes",
				errs.ErrInvalidNumOfDataPoints, extractMaxPoints)
		}
		total += n
	}

	return total, nil
}

// extractChunkSizes returns the point count of each output blob:
// members holds the point count of each source blob that has points of the metric, in order, and total their sum.
func extractChunkSizes(pointsPerBlob int, members []int, total int) ([]int, error) {
	switch {
	case pointsPerBlob == ExtractPerSourceBlob:
		return members, nil
	case pointsPerBlob == ExtractSingleBlob:
		return []int{total}, nil
	case pointsPerBlob < 0:
		return nil, fmt.Errorf("%w: pointsPerBlob %d", errs.ErrInvalidNumOfDataPoints, pointsPerBlob)
	}

	sizes := make([]int, 0, (total-1)/pointsPerBlob+1)
	for left := total; left > 0; left -= pointsPerBlob {
		sizes = append(sizes, min(left, pointsPerBlob))
	}

	return sizes, nil
}

// copiedBlobSize returns the size of a blob made of parts of the given lengths,
// or errs.ErrBlobSizeExceedsLimit when the blob would not fit the header's uint32 offsets.
// It adds in 64 bits: a source column may be as long as an int holds, so the sum can pass an int on a 32-bit platform.
func copiedBlobSize(parts ...int) (int, error) {
	var size uint64
	for _, n := range parts {
		size += uint64(n) //nolint:gosec // a length is not negative
	}
	if size > maxBlobBytes {
		return 0, fmt.Errorf("%w: computed %d bytes", errs.ErrBlobSizeExceedsLimit, size)
	}

	// At most maxBlobBytes, which fits an int on every platform.
	return int(size), nil
}

// startMetric starts the metric on an encoder of either kind with n points, by its name when the source knows one.
func (src *extractSource) startMetric(encoder interface {
	StartMetricName(metricName string, numOfDataPoints int) error
	StartMetricID(metricID uint64, numOfDataPoints int) error
}, n int,
) error {
	if src.hasName {
		return encoder.StartMetricName(src.name, n)
	}

	return encoder.StartMetricID(src.id, n)
}

// next returns the start time of the output blob whose first timestamp is given.
// It is the timestamp's conversion, compared as the microseconds the header stores,
// or one microsecond past the blob before when it would not be later than that one.
func (s *extractStartTimes) next(firstTimestamp int64) (time.Time, error) {
	startMicro := firstTimestamp
	if s.convert != nil {
		t := s.convert(firstTimestamp)
		// Time.UnixMicro is undefined outside the header's range, so the bounds are compared as times.
		// It drops what is finer than a microsecond, so the range ends a microsecond past the last one stored.
		if t.Before(time.UnixMicro(math.MinInt64)) || !t.Before(time.UnixMicro(math.MaxInt64).Add(time.Microsecond)) {
			return time.Time{}, fmt.Errorf("%w: start time %s for timestamp %d does not fit the blob header",
				errs.ErrInvalidExtractOption, t.UTC().Format(time.RFC3339Nano), firstTimestamp)
		}
		startMicro = t.UnixMicro()
	}

	if s.started && startMicro <= s.prev {
		if s.prev == math.MaxInt64 {
			return time.Time{}, fmt.Errorf("%w: no start time later than the blob before it can be stored",
				errs.ErrInvalidExtractOption)
		}
		startMicro = s.prev + 1
	}
	s.prev, s.started = startMicro, true

	return time.UnixMicro(startMicro), nil
}
