package blob

import (
	"cmp"
	"iter"
	"slices"
	"time"

	"github.com/arloliu/mebo/encoding"
	"github.com/arloliu/mebo/format"
	ienc "github.com/arloliu/mebo/internal/encoding"
	"github.com/arloliu/mebo/section"
)

// NumericDataPoint represents a single data point with timestamp, value, and optional tag.
// The NumericBlob methods return iterators of these data points.
type NumericDataPoint struct {
	// Ts is the timestamp, the unit is defined by the caller when adding data points in NumericEncoder
	Ts int64
	// Val is the float value
	Val float64
	// Tag is the optional tag associated with this data point
	Tag string
}

// NumericBlob represents a decoded blob of float values with associated timestamps and optional tags.
type NumericBlob struct {
	blobBase                                        // Embedded base: engine, startTime, tsEncType, sameByteOrder, flags
	index      indexMaps[section.NumericIndexEntry] // Metric ID/name → IndexEntry mappings
	tsPayload  []byte
	valPayload []byte
	tagPayload []byte
	sharedTs   *sharedTimestamps // Pre-decoded timestamps of the shared-timestamp groups (nil if no shared TS)
}

var _ BlobReader = NumericBlob{}

// sharedTimestampGroup is one shared-timestamp group:
// the TimestampOffset that several metrics reference and its timestamps, decoded once at open.
type sharedTimestampGroup struct {
	offset int
	ts     []int64
	// sorted records that ts was found non-decreasing when it was decoded.
	// False means only that it was not established, so a reader checks the timestamps itself.
	sorted bool
}

// sharedTimestamps holds a blob's shared-timestamp groups sorted by offset,
// with the first one duplicated in first so that the one-group case,
// which is what WithSharedTimestamps produces, is a field compare.
// A map lookup here cost the point accessors a hash and a probe per call.
type sharedTimestamps struct {
	first  sharedTimestampGroup
	groups []sharedTimestampGroup
}

// sharedTimestampsLinearMax is the group count up to which lookups scan
// the groups instead of binary-searching them.
const sharedTimestampsLinearMax = 8

// lookup returns the pre-decoded timestamps of the group at the given
// TimestampOffset, or nil when no group has that offset
// (a found group's slice is never nil, even when empty);
// a nil receiver (a blob without shared timestamps) has no groups.
// It is small enough for the point accessors to inline the common case,
// and it takes a pointer:
// a value-receiver method on the blob copied the whole blob on every call.
func (s *sharedTimestamps) lookup(offset int) []int64 {
	if s != nil && s.first.offset == offset {
		return s.first.ts
	}

	return s.lookupRest(offset)
}

// sortedAt reports whether the group at the given TimestampOffset was found non-decreasing at open.
// It is for resolution, which runs once per handle, and not for the point accessors.
func (s *sharedTimestamps) sortedAt(offset int) bool {
	if s == nil {
		return false
	}
	if s.first.offset == offset {
		return s.first.sorted
	}
	for i := 1; i < len(s.groups); i++ {
		if s.groups[i].offset == offset {
			return s.groups[i].sorted
		}
	}

	return false
}

// lookupRest searches the groups after the first,
// scanning up to sharedTimestampsLinearMax groups and binary-searching more (they are sorted by offset).
func (s *sharedTimestamps) lookupRest(offset int) []int64 {
	if s == nil {
		return nil
	}
	groups := s.groups
	if len(groups) <= sharedTimestampsLinearMax {
		for i := 1; i < len(groups); i++ {
			if groups[i].offset == offset {
				return groups[i].ts
			}
		}

		return nil
	}

	i, found := slices.BinarySearchFunc(groups, offset, func(g sharedTimestampGroup, o int) int {
		return cmp.Compare(g.offset, o)
	})
	if !found {
		return nil
	}

	return groups[i].ts
}

// IsNumeric returns true if it's a numeric blob.
func (b NumericBlob) IsNumeric() bool {
	return true
}

// IsText returns true if it's a text blob.
func (b NumericBlob) IsText() bool {
	return false
}

// AsNumeric attempts to cast to NumericBlob, returns false if not numeric.
func (b NumericBlob) AsNumeric() (NumericBlob, bool) {
	return b, true
}

// AsText attempts to cast to TextBlob, returns false if not text.
func (b NumericBlob) AsText() (TextBlob, bool) {
	return TextBlob{}, false
}

// StartTime returns the start time of the blob.
func (b NumericBlob) StartTime() time.Time {
	if b.startTimeMicros == 0 && b.index.IsEmpty() {
		return time.Time{}
	}

	return time.UnixMicro(b.startTimeMicros).UTC()
}

// MetricCount returns the number of metrics in the blob.
func (b NumericBlob) MetricCount() int {
	return b.index.MetricCount()
}

// HasMetricID checks if the blob contains the given metric ID.
func (b NumericBlob) HasMetricID(metricID uint64) bool {
	return b.index.HasMetricID(metricID)
}

// HasMetricName checks if the blob contains the given metric name.
// If the blob has no metric names payload, the name is hashed with xxHash64
// and matched by metric ID instead.
func (b NumericBlob) HasMetricName(metricName string) bool {
	return b.index.HasMetricName(metricName)
}

// MetricIDs returns a cloned slice of all metric IDs in the blob, in index order.
// For a V1 layout blob, index order is the order the metrics were encoded;
// for a V2 layout blob, it is ascending MetricID order.
// The returned slice is safe to modify; it does not reference internal state.
func (b NumericBlob) MetricIDs() []uint64 {
	return b.index.MetricIDs()
}

// MetricNames returns a cloned slice of all metric names in the blob.
// Returns an empty slice if the blob was encoded without metric names (i.e., using StartMetricID).
// The returned slice is safe to modify; it does not reference internal state.
func (b NumericBlob) MetricNames() []string {
	return b.index.MetricNames()
}

// Len returns the number of data points for the given metric ID.
// If the metric ID does not exist, it returns 0.
//
// It is useful for calculating global indices across multiple blobs without
// needing to decode any timestamps or values.
func (b NumericBlob) Len(metricID uint64) int {
	return b.index.Len(metricID)
}

// LenByName returns the number of data points for the given metric name.
//
// Behavior:
//   - If byName map exists (hash collision detected): performs direct name lookup.
//   - If byName is nil (normal case): hashes the name and falls back to Len(metricID).
//     This works because metric IDs are deterministic xxHash64 hashes of metric names.
//
// Returns 0 if the metric name is not found.
func (b NumericBlob) LenByName(metricName string) int {
	return b.index.LenByName(metricName)
}

// All returns an iterator over (index, NumericDataPoint) for the given metric ID.
// The index starts from 0 and increments for each data point.
// NumericDataPoint contains timestamp, value, and optional tag.
//
// Use this method when you need all three fields (timestamp, value, tag) together.
// If you only need one field, prefer AllTimestamps, AllValues, or AllTags,
// as they avoid constructing the full NumericDataPoint for each iteration step.
//
// On a blob without tags, a metric that shares its timestamps with another one reads the timestamps decoded
// when the blob was opened and decodes its values only, under the conditions ForEach names.
//
// Parameters:
//   - metricID: The metric ID to iterate over.
//
// Returns:
//   - iter.Seq2[int, NumericDataPoint]: Iterator yielding (0-based index, data point) pairs.
//     Returns an empty iterator if the metric ID is not found.
//
// Example:
//
//	for idx, dp := range blob.All(metricID) {
//	    fmt.Printf("[%d] ts=%d, val=%f, tag=%s\n", idx, dp.Ts, dp.Val, dp.Tag)
//	}
func (b NumericBlob) All(metricID uint64) iter.Seq2[int, NumericDataPoint] {
	entry, ok := b.index.GetByID(metricID)
	if !ok {
		return func(yield func(int, NumericDataPoint) bool) {}
	}

	return b.allFromEntry(entry)
}

// AllByName returns an iterator over (index, NumericDataPoint) for the given metric name.
// The index starts from 0 and increments for each data point.
// It walks the metric as All does.
//
// Parameters:
//   - metricName: The metric name to look up.
//
// Returns:
//   - iter.Seq2[int, NumericDataPoint]: Iterator yielding (0-based index, data point) pairs.
//     Returns an empty iterator if the metric name is not found.
//
// Example:
//
//	for idx, dp := range blob.AllByName("cpu.usage") {
//	    fmt.Printf("[%d] ts=%d, val=%f\n", idx, dp.Ts, dp.Val)
//	}
func (b NumericBlob) AllByName(metricName string) iter.Seq2[int, NumericDataPoint] {
	entry, ok := b.lookupMetricEntry(metricName)
	if !ok {
		return func(yield func(int, NumericDataPoint) bool) {}
	}

	return b.allFromEntry(entry)
}

// AllTimestamps returns an iterator over all timestamps for the given metric ID.
//
// Parameters:
//   - metricID: The metric ID to iterate over.
//
// Returns:
//   - iter.Seq[int64]: Iterator yielding decoded timestamps in insertion order.
//     Returns an empty iterator if the metric ID is not found.
func (b NumericBlob) AllTimestamps(metricID uint64) iter.Seq[int64] {
	entry, ok := b.index.GetByID(metricID)
	if !ok {
		return func(yield func(int64) bool) {}
	}

	return b.allTimestampsFromEntry(entry)
}

// AllTimestampsByName returns all timestamps for the given metric name.
//
// Returns an empty sequence if the metric name is not found.
func (b NumericBlob) AllTimestampsByName(metricName string) iter.Seq[int64] {
	entry, ok := b.lookupMetricEntry(metricName)
	if !ok {
		return func(yield func(int64) bool) {}
	}

	return b.allTimestampsFromEntry(entry)
}

// AllValues returns an iterator over all float64 values for the given metric ID.
//
// Parameters:
//   - metricID: The metric ID to iterate over.
//
// Returns:
//   - iter.Seq[float64]: Iterator yielding decoded values in insertion order.
//     Returns an empty iterator if the metric ID is not found.
func (b NumericBlob) AllValues(metricID uint64) iter.Seq[float64] {
	entry, ok := b.index.GetByID(metricID)
	if !ok {
		return func(yield func(float64) bool) {}
	}

	return b.allValuesFromEntry(entry)
}

// AllValuesByName returns all values for the given metric name.
//
// Returns an empty sequence if the metric name is not found.
func (b NumericBlob) AllValuesByName(metricName string) iter.Seq[float64] {
	entry, ok := b.lookupMetricEntry(metricName)
	if !ok {
		return func(yield func(float64) bool) {}
	}

	return b.allValuesFromEntry(entry)
}

// AllTags returns a sequence of tags for the given metric ID.
// Tags are always stored as strings and may be empty.
//
// Returns an empty sequence if tags are not enabled (HasTag() == false).
// This includes both cases where tags were disabled at encoding time
// or optimized away due to all tags being empty.
//
// Example:
//
//	for tag := range blob.AllTags(metricID) {
//	    fmt.Println(tag)
//	}
func (b NumericBlob) AllTags(metricID uint64) iter.Seq[string] {
	// Return empty iterator if tags are not enabled
	// This handles both tags disabled and tags optimized away
	if !b.HasTag() {
		return func(yield func(string) bool) {}
	}

	entry, ok := b.index.GetByID(metricID)
	if !ok {
		return func(yield func(string) bool) {}
	}

	return b.allTagsFromEntry(entry)
}

// AllTagsByName returns all tags for the given metric name.
//
// Returns an empty sequence if tags are not enabled or the metric name is not found.
func (b NumericBlob) AllTagsByName(metricName string) iter.Seq[string] {
	// Return empty iterator if tags are not enabled
	if !b.HasTag() {
		return func(yield func(string) bool) {}
	}

	entry, ok := b.lookupMetricEntry(metricName)
	if !ok {
		return func(yield func(string) bool) {}
	}

	return b.allTagsFromEntry(entry)
}

// TimestampAt returns the timestamp at the specified index for the given metric.
// The index is 0-based within this blob.
//
// Returns (timestamp, true) if successful, or (0, false) if:
//   - The metric doesn't exist in this blob
//   - The index is out of bounds
//   - The timestamp encoding isn't Raw, Delta, or DeltaPacked
//
// Performance: O(1) for Raw, and O(1) for any encoding when the metric shares its
// timestamps with other metrics (WithSharedTimestamps), since shared timestamps are
// decoded once when the blob is opened. Otherwise Delta and DeltaPacked must
// sequentially decode every preceding value in the metric to reconstruct the running
// sum, so both are O(index) (worst case O(n)) — prefer Raw or shared timestamps when
// random access matters, or materialize the blob for O(1) access regardless of encoding.
func (b NumericBlob) TimestampAt(metricID uint64, index int) (int64, bool) {
	entry := b.index.entryByID(metricID)
	if entry == nil {
		return 0, false
	}

	return b.timestampAtFromEntry(entry, index)
}

// TimestampAtByName returns the timestamp at the specified index for the given metric name.
// The index is 0-based within this blob.
//
// Returns (timestamp, true) if successful, or (0, false) if:
//   - The metric name doesn't exist in this blob
//   - The index is out of bounds
//   - The timestamp encoding isn't Raw, Delta, or DeltaPacked
//
// Performance: see TimestampAt — same dispatch, same complexity per encoding.
func (b NumericBlob) TimestampAtByName(metricName string, index int) (int64, bool) {
	entry := b.index.entryByName(metricName)
	if entry == nil {
		return 0, false
	}

	return b.timestampAtFromEntry(entry, index)
}

// ValueAt returns the value at the specified index for the given metric.
// The index is 0-based within this blob.
//
// Returns (value, true) if successful, or (0, false) if:
//   - The metric doesn't exist in this blob
//   - The index is out of bounds
//   - The value encoding isn't Raw, Gorilla, Chimp, ALP, or ALP-RLE
//
// Performance varies sharply by value encoding:
//   - Raw: O(1), a direct offset into a fixed-width array.
//   - ALP: O(1) windowed bit read plus O(log k) binary search over that column's
//     exception sidecar, where k is the number of exceptions in the column (not
//     the column length) — much closer to O(1) than to Gorilla/Chimp in practice.
//   - ALP-RLE: as ALP, plus a popcount over the column's run-start bitmap up to index
//     (O(index/64) word operations) for columns that use the runs layout.
//   - Gorilla, Chimp: O(index) (worst case O(n)) — both must sequentially decode
//     the XOR chain from the start of the column to reconstruct the value at index.
//
// Prefer Raw, ALP or ALP-RLE values when random access matters, or materialize the blob
// for O(1) access regardless of encoding.
func (b NumericBlob) ValueAt(metricID uint64, index int) (float64, bool) {
	entry := b.index.entryByID(metricID)
	if entry == nil {
		return 0, false
	}

	return b.valueAtFromEntry(entry, index)
}

// ValueAtByName returns the value at the specified index for the given metric name.
// The index is 0-based within this blob.
//
// Returns (value, true) if successful, or (0, false) if:
//   - The metric name doesn't exist in this blob
//   - The index is out of bounds
//   - The value encoding isn't Raw, Gorilla, Chimp, ALP, or ALP-RLE
//
// Performance: see ValueAt — same dispatch, same complexity per encoding.
func (b NumericBlob) ValueAtByName(metricName string, index int) (float64, bool) {
	entry := b.index.entryByName(metricName)
	if entry == nil {
		return 0, false
	}

	return b.valueAtFromEntry(entry, index)
}

// TagAt returns the tag at the specified index for the given metric.
// The index is 0-based within this blob.
//
// Returns (tag, true) if successful, or ("", false) if:
//   - The metric doesn't exist in this blob
//   - The index is out of bounds
//
// Returns ("", true) if tags are not enabled but the metric and index are valid.
//
// Performance: O(index) - tags are variable-length, so earlier tags are skipped.
//
// Example:
//
//	if tag, ok := blob.TagAt(metricID, 5); ok {
//	    fmt.Printf("Tag at index 5: %s\n", tag)
//	}
func (b NumericBlob) TagAt(metricID uint64, index int) (string, bool) {
	entry := b.index.entryByID(metricID)
	if entry == nil {
		return "", false
	}

	// Check bounds first
	if index < 0 || index >= entry.Count {
		return "", false
	}

	// If tags weren't enabled, return empty string
	if !b.HasTag() {
		return "", true
	}

	return b.tagAtFromEntry(entry, index)
}

// TagAtByName returns the tag at the specified index for the given metric name.
// The index is 0-based within this blob.
//
// Returns (tag, true) if successful, or ("", false) if:
//   - The metric name doesn't exist in this blob
//   - The index is out of bounds
//
// Returns ("", true) if tags are not enabled but the metric and index are valid.
func (b NumericBlob) TagAtByName(metricName string, index int) (string, bool) {
	entry := b.index.entryByName(metricName)
	if entry == nil {
		return "", false
	}

	// Check bounds first
	if index < 0 || index >= entry.Count {
		return "", false
	}

	// If tags weren't enabled, return empty string
	if !b.HasTag() {
		return "", true
	}

	return b.tagAtFromEntry(entry, index)
}

// lookupMetricEntry returns the index entry for a metric name.
// Returns (entry, true) if found, or (zero-value, false) if not found.
func (b NumericBlob) lookupMetricEntry(metricName string) (section.NumericIndexEntry, bool) {
	return b.index.GetByName(metricName)
}

// Internal helper methods that work with NumericIndexEntry directly.
// These eliminate duplication between ByID and ByName methods.

// safeSlice returns payload[offset:offset+length] when that range lies fully
// within payload, or nil,false otherwise. It guards the public iteration and
// random-access paths against corrupt or crafted index entries whose
// offset/length fall outside the payload, so they return empty results instead
// of panicking. The comparison is written to avoid int overflow on hostile
// offset/length values.
func safeSlice(payload []byte, offset, length int) ([]byte, bool) {
	if offset < 0 || length < 0 || offset > len(payload) || length > len(payload)-offset {
		return nil, false
	}

	return payload[offset : offset+length], true
}

// allFromEntry returns an iterator over (index, NumericDataPoint) for the given entry.
func (b NumericBlob) allFromEntry(entry section.NumericIndexEntry) iter.Seq2[int, NumericDataPoint] {
	if entry.Count == 0 {
		return func(yield func(int, NumericDataPoint) bool) {}
	}

	// Guard against corrupt/crafted index entries whose offsets fall outside the
	// payloads; return an empty iterator rather than panicking on the slice.
	tsBytes, tsOk := safeSlice(b.tsPayload, entry.TimestampOffset, entry.TimestampLength)
	valBytes, valOk := safeSlice(b.valPayload, entry.ValueOffset, entry.ValueLength)
	if !tsOk || !valOk {
		return func(yield func(int, NumericDataPoint) bool) {}
	}

	var tagBytes []byte
	if b.HasTag() && len(b.tagPayload) > 0 {
		var tagOk bool
		tagBytes, tagOk = safeSlice(b.tagPayload, entry.TagOffset, entry.TagLength)
		if !tagOk {
			return func(yield func(int, NumericDataPoint) bool) {}
		}
	}

	// A metric whose shared timestamps were decoded at open pairs its value column with them, as forEachFromEntry does,
	// instead of decoding them again; pairsWithTimestamps holds the conditions.
	if !b.HasTag() {
		if ts := b.sharedTs.lookup(entry.TimestampOffset); ts != nil && b.pairsWithTimestamps(ts, valBytes, entry.Count) {
			return b.allOverTimestamps(ts, valBytes, entry.Count)
		}
	}

	// Return optimized iterator based on encoding types
	return b.allDataPoints(tsBytes, valBytes, tagBytes, entry.Count)
}

// allOverTimestamps returns the iterator of forEachPointsOverTimestamps, for a column pairsWithTimestamps accepts.
// ALP and ALP-RLE values are decoded here, once, into a slice the iterator owns, as allDataPointsMaterialized decodes them:
// every walk yields the same values whatever the decode pool holds, and a column cut in memory faults here, not in a walk.
// The other iterators capture the blob's base and the two columns, not the whole NumericBlob, and decode on every walk.
func (b NumericBlob) allOverTimestamps(ts []int64, valBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	if enc := b.ValueEncoding(); enc == format.TypeALP || enc == format.TypeALPRLE {
		vals := make([]float64, count)
		vals = vals[:b.decodeValuesSlice(valBytes, count, vals)]
		ts = ts[:len(vals)]

		return func(yield func(int, NumericDataPoint) bool) {
			forEachDecoded(ts, vals, yield)
		}
	}

	base := b.blobBase

	return func(yield func(int, NumericDataPoint) bool) {
		NumericBlob{blobBase: base}.forEachPointsOverTimestamps(ts, valBytes, count, yield)
	}
}

// allTimestampsFromEntry returns an iterator over all timestamps for the given entry.
func (b NumericBlob) allTimestampsFromEntry(entry section.NumericIndexEntry) iter.Seq[int64] {
	if entry.Count == 0 {
		return func(yield func(int64) bool) {}
	}

	// Fast path: return cached pre-decoded timestamps for shared-TS metrics
	if cached := b.sharedTs.lookup(entry.TimestampOffset); cached != nil {
		return func(yield func(int64) bool) {
			for _, ts := range cached {
				if !yield(ts) {
					return
				}
			}
		}
	}

	tsBytes, ok := safeSlice(b.tsPayload, entry.TimestampOffset, entry.TimestampLength)
	if !ok {
		return func(yield func(int64) bool) {}
	}

	return b.decodeTimestamps(tsBytes, entry.Count)
}

// allValuesFromEntry returns an iterator over all values for the given entry.
func (b NumericBlob) allValuesFromEntry(entry section.NumericIndexEntry) iter.Seq[float64] {
	if entry.Count == 0 {
		return func(yield func(float64) bool) {}
	}

	valBytes, ok := safeSlice(b.valPayload, entry.ValueOffset, entry.ValueLength)
	if !ok {
		return func(yield func(float64) bool) {}
	}

	return b.decodeValues(valBytes, entry.Count)
}

// decodeTagsInto decodes the entry's tags into dst[:entry.Count] and returns how many it wrote,
// the rows allTagsFromEntry yields: empty tags on a blob without tags, none for an invalid range.
// The tags of one call share a single string copy of the column, so materializing a column costs one allocation.
// dst must hold at least entry.Count elements.
func (b NumericBlob) decodeTagsInto(entry section.NumericIndexEntry, dst []string) int {
	count := entry.Count
	if count == 0 {
		return 0
	}
	dst = dst[:count]

	if !b.HasTag() || len(b.tagPayload) == 0 {
		clear(dst)
		return count
	}

	tagBytes, ok := safeSlice(b.tagPayload, entry.TagOffset, entry.TagLength)
	if !ok {
		return 0
	}

	var decoder ienc.TagDecoder

	return decoder.DecodeInto(tagBytes, dst)
}

// allTagsFromEntry returns an iterator over all tags for the given entry.
func (b NumericBlob) allTagsFromEntry(entry section.NumericIndexEntry) iter.Seq[string] {
	count := entry.Count
	if count == 0 {
		return func(yield func(string) bool) {}
	}

	// If tags are disabled, return empty strings
	if !b.HasTag() || len(b.tagPayload) == 0 {
		return func(yield func(string) bool) {
			for range count {
				if !yield("") {
					break
				}
			}
		}
	}

	tagBytes, ok := safeSlice(b.tagPayload, entry.TagOffset, entry.TagLength)
	if !ok {
		return func(yield func(string) bool) {}
	}

	return b.decodeTags(tagBytes, count)
}

// timestampAtFromEntry returns the timestamp at the specified index for the given entry.
func (b NumericBlob) timestampAtFromEntry(entry *section.NumericIndexEntry, index int) (int64, bool) {
	count := entry.Count
	if index < 0 || index >= count {
		return 0, false
	}

	// Fast path: shared timestamps were pre-decoded when the blob was opened.
	if cached := b.sharedTs.lookup(entry.TimestampOffset); index < len(cached) {
		return cached[index], true
	}

	tsBytes, ok := safeSlice(b.tsPayload, entry.TimestampOffset, entry.TimestampLength)
	if !ok {
		return 0, false
	}

	switch b.tsEncType {
	case format.TypeRaw:
		engine := b.Engine()
		if b.sameByteOrder {
			decoder := ienc.NewTimestampRawUnsafeDecoder(engine)
			return decoder.At(tsBytes, index, count)
		}

		decoder := ienc.NewTimestampRawDecoder(engine)

		return decoder.At(tsBytes, index, count)
	case format.TypeDelta:
		decoder := ienc.NewTimestampDeltaDecoder()
		return decoder.At(tsBytes, index, count)
	case format.TypeDeltaPacked:
		var decoder ienc.TimestampDeltaPackedDecoder
		return decoder.At(tsBytes, index, count)
	case format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE:
		// Value-only encodings: header validation rejects them as timestamp encodings.
		fallthrough
	default:
		// No encoding, as on a zero-value blob, or an unknown one.
		return 0, false
	}
}

// valueAtFromEntry returns the value at the specified index for the given entry.
func (b NumericBlob) valueAtFromEntry(entry *section.NumericIndexEntry, index int) (float64, bool) {
	count := entry.Count
	if index < 0 || index >= count {
		return 0, false
	}

	// Read only this metric's own value range: variable-length codecs given
	// the payload suffix would run on into the next metric's bytes.
	valBytes, ok := safeSlice(b.valPayload, entry.ValueOffset, entry.ValueLength)
	if !ok {
		return 0, false
	}

	switch b.ValueEncoding() {
	case format.TypeRaw:
		// Raw encoding: fixed 8 bytes per float64 (length checked at decode)
		engine := b.Engine()
		if b.sameByteOrder {
			decoder := ienc.NewNumericRawUnsafeDecoder(engine)
			return decoder.At(valBytes, index, count)
		}

		decoder := ienc.NewNumericRawDecoder(engine)

		return decoder.At(valBytes, index, count)
	case format.TypeGorilla:
		decoder := ienc.NewNumericGorillaDecoder()

		return decoder.At(valBytes, index, count)
	case format.TypeChimp:
		decoder := ienc.NewNumericChimpDecoder()

		return decoder.At(valBytes, index, count)
	case format.TypeALP, format.TypeALPRLE:
		// ALP needs the endian engine.
		engine := b.Engine()
		decoder := ienc.NewNumericALPDecoder(engine)

		return decoder.At(valBytes, index, count)
	case format.TypeDelta, format.TypeDeltaPacked:
		// Timestamp-only encodings: header validation rejects them as value encodings.
		fallthrough
	default:
		// No encoding, as on a zero-value blob, or an unknown one.
		return 0, false
	}
}

// tagAtFromEntry returns the tag at the specified index for the given entry.
func (b NumericBlob) tagAtFromEntry(entry *section.NumericIndexEntry, index int) (string, bool) {
	count := entry.Count
	if index < 0 || index >= count {
		return "", false
	}

	// Read only this metric's own tag range, like allFromEntry.
	tagBytes, ok := safeSlice(b.tagPayload, entry.TagOffset, entry.TagLength)
	if !ok {
		return "", false
	}

	decoder := ienc.NewTagDecoder(b.Engine())

	return decoder.At(tagBytes, index, count)
}

// allDataPoints creates an optimized iterator for (index, NumericDataPoint).
// It selects the fastest decoder combination based on encoding types and byte order.
//
// Optimized paths:
//   - Raw + Raw: Uses At() for both (O(1) random access) - fastest
//   - Raw + Gorilla: Uses At() for timestamps, All() for values - fast
//   - Delta + Gorilla: Uses All() for both (sequential decoding) - default config
//   - Delta + Raw: Uses All() for timestamps, At() for values - fast
//
// All other combinations fall back to generic implementation.
func (b NumericBlob) allDataPoints(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	// ALP and ALP-RLE values have no stateful fused decoder, so the generic path would pay
	// per-point iter.Pull overhead. Materialize ts+values via DecodeAll and zip
	// instead (works for any timestamp encoding).
	if enc := b.ValueEncoding(); enc == format.TypeALP || enc == format.TypeALPRLE {
		return b.allDataPointsMaterialized(tsBytes, valBytes, tagBytes, count)
	}

	// Fastest path: optimize for raw encoding (supports random access via At())
	if b.tsEncType == format.TypeRaw && b.ValueEncoding() == format.TypeRaw {
		return b.allDataPointsRaw(tsBytes, valBytes, tagBytes, count)
	}

	// Fast path: optimize for raw timestamps + gorilla values
	if b.tsEncType == format.TypeRaw && b.ValueEncoding() == format.TypeGorilla {
		return b.allDataPointsRawGorilla(tsBytes, valBytes, tagBytes, count)
	}

	// Fast path: optimize for raw timestamps + chimp values
	if b.tsEncType == format.TypeRaw && b.ValueEncoding() == format.TypeChimp {
		return b.allDataPointsRawChimp(tsBytes, valBytes, tagBytes, count)
	}

	// High-priority path: optimize for delta + gorilla (DEFAULT CONFIGURATION)
	// This is the most commonly used encoding combination in production
	if b.tsEncType == format.TypeDelta && b.ValueEncoding() == format.TypeGorilla {
		return b.allDataPointsDeltaGorilla(tsBytes, valBytes, tagBytes, count)
	}

	// High-priority path: optimize for delta + chimp
	if b.tsEncType == format.TypeDelta && b.ValueEncoding() == format.TypeChimp {
		return b.allDataPointsDeltaChimp(tsBytes, valBytes, tagBytes, count)
	}

	// Faster path: optimize for delta timestamps + raw values (common for time-series)
	if b.tsEncType == format.TypeDelta && b.ValueEncoding() == format.TypeRaw {
		return b.allDataPointsDeltaRaw(tsBytes, valBytes, tagBytes, count)
	}

	// DeltaPacked paths: Group Varint timestamp encoding with various value encodings
	if b.tsEncType == format.TypeDeltaPacked {
		switch b.ValueEncoding() {
		case format.TypeGorilla:
			return b.allDataPointsDeltaPackedGorilla(tsBytes, valBytes, tagBytes, count)
		case format.TypeChimp:
			return b.allDataPointsDeltaPackedChimp(tsBytes, valBytes, tagBytes, count)
		case format.TypeRaw:
			return b.allDataPointsDeltaPackedRaw(tsBytes, valBytes, tagBytes, count)
		case format.TypeALP, format.TypeALPRLE, format.TypeDelta, format.TypeDeltaPacked:
			// No DeltaPacked loop for ALP values: the generic path below handles them.
			// Delta and DeltaPacked are timestamp-only: header validation rejects them as value encodings.
			fallthrough
		default:
		}
	}

	// Generic fallback for other combinations, use iter.Pull for synchronization.
	// This works for all encoding combinations but is slower (not that slow).
	return b.allDataPointsGeneric(tsBytes, valBytes, tagBytes, count)
}

// allDataPointsRaw handles raw encoding for timestamps and values.
// Uses At() for ts/val (O(1) direct memory access - fastest possible).
// Walks the tag column once when tags are enabled (avoids O(N²) scanning in At()).
func (b NumericBlob) allDataPointsRaw(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	var tsDecoder encoding.ColumnarDecoder[int64]
	var valDecoder encoding.ColumnarDecoder[float64]

	engine := b.Engine()
	if b.sameByteOrder {
		tsDecoder = ienc.NewTimestampRawUnsafeDecoder(engine)
		valDecoder = ienc.NewNumericRawUnsafeDecoder(engine)
	} else {
		tsDecoder = ienc.NewTimestampRawDecoder(engine)
		valDecoder = ienc.NewNumericRawDecoder(engine)
	}

	// The tag dispatch happens before the closure is built so the returned
	// iterator captures only the decoders and payload slices, not the whole
	// NumericBlob (a fat capture that would heap-allocate on every All call).
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachRaw(tsDecoder, valDecoder, tsBytes, valBytes, count, yield)
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachRawTagged(tsDecoder, valDecoder, tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsDeltaRaw handles delta timestamps with raw values and tags.
// Uses the callback-style fused delta decoder for ts (delta requires sequential).
// Uses At() for values (O(1) direct memory access for raw encoding).
// Uses fused delta+tag decoder when tags are enabled to eliminate iter.Pull.
func (b NumericBlob) allDataPointsDeltaRaw(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	var valDecoder encoding.ColumnarDecoder[float64]

	engine := b.Engine()
	if b.sameByteOrder {
		valDecoder = ienc.NewNumericRawUnsafeDecoder(engine)
	} else {
		valDecoder = ienc.NewNumericRawDecoder(engine)
	}

	// Dispatch on tags before building the closure so the returned iterator
	// captures only the decoder and payload slices, not the whole NumericBlob.
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachDeltaRaw(valDecoder, tsBytes, valBytes, count, yield)
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachDeltaRawTagged(valDecoder, tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsDeltaGorilla handles delta timestamps with Gorilla values.
//
// Uses a fused decoder that inlines both delta-of-delta timestamp decoding and
// Gorilla XOR value decoding into a single loop, eliminating iter.Pull overhead.
// This is the optimized path for the default encoding configuration (Delta + Gorilla).
//
// Performance: Eliminates coroutine creation and context-switch overhead from iter.Pull,
// providing ~20-40% faster iteration compared to the synchronized iterator approach.
//
// Parameters:
//   - tsBytes: Encoded timestamp data (delta-of-delta format)
//   - valBytes: Encoded value data (Gorilla XOR format)
//   - tagBytes: Encoded tag data (varint strings)
//   - count: Number of data points
//
// Returns:
//   - iter.Seq2[int, NumericDataPoint]: Iterator yielding (index, data point) pairs
func (b NumericBlob) allDataPointsDeltaGorilla(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	// Dispatch on tags before building the closure so the returned iterator
	// captures only the payload slices, not the whole NumericBlob. The
	// callback-style Each decoder keeps the adapter closure and loop state on
	// the stack (range-over-func here would force them to the heap).
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			ienc.FusedDeltaGorillaEach(tsBytes, valBytes, count, func(i int, ts int64, val float64) bool {
				return yield(i, NumericDataPoint{Ts: ts, Val: val})
			})
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachDeltaGorillaTagged(tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsDeltaChimp handles delta timestamps with Chimp values.
//
// Uses a fused decoder that inlines both delta-of-delta timestamp decoding and
// Chimp XOR value decoding into a single loop, eliminating iter.Pull overhead.
// This is the optimized path for the Delta + Chimp encoding configuration.
//
// Parameters:
//   - tsBytes: Encoded timestamp data (delta-of-delta format)
//   - valBytes: Encoded value data (Chimp XOR format)
//   - tagBytes: Encoded tag data (varint strings)
//   - count: Number of data points
//
// Returns:
//   - iter.Seq2[int, NumericDataPoint]: Iterator yielding (index, data point) pairs
func (b NumericBlob) allDataPointsDeltaChimp(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	// Dispatch on tags before building the closure so the returned iterator
	// captures only the payload slices, not the whole NumericBlob.
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			ienc.FusedDeltaChimpEach(tsBytes, valBytes, count, func(i int, ts int64, val float64) bool {
				return yield(i, NumericDataPoint{Ts: ts, Val: val})
			})
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachDeltaChimpTagged(tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsDeltaPackedRaw handles Group Varint packed timestamps with raw values.
// Without tags and in the host's byte order it runs forEachDeltaPackedRawNative, which bulk-decodes the timestamps;
// otherwise it uses the fused Each loop for timestamps (sequential) and At() for values (O(1) random access).
func (b NumericBlob) allDataPointsDeltaPackedRaw(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	var valDecoder encoding.ColumnarDecoder[float64]

	engine := b.Engine()
	if b.sameByteOrder && !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachDeltaPackedRawNative(engine, tsBytes, valBytes, count, yield)
		}
	}
	if b.sameByteOrder {
		valDecoder = ienc.NewNumericRawUnsafeDecoder(engine)
	} else {
		valDecoder = ienc.NewNumericRawDecoder(engine)
	}

	// Dispatch on tags before building the closure so the returned iterator
	// captures only the decoder and payload slices, not the whole NumericBlob.
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachDeltaPackedRaw(valDecoder, tsBytes, valBytes, count, yield)
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachDeltaPackedRawTagged(valDecoder, tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsDeltaPackedGorilla handles Group Varint packed timestamps with Gorilla values.
//
// Uses a fused decoder that inlines both Group Varint packed timestamp decoding and
// Gorilla XOR value decoding into a single loop, eliminating iter.Pull overhead.
//
// Parameters:
//   - tsBytes: Encoded timestamp data (Group Varint packed delta-of-delta format)
//   - valBytes: Encoded value data (Gorilla XOR format)
//   - tagBytes: Encoded tag data (varint strings)
//   - count: Number of data points
//
// Returns:
//   - iter.Seq2[int, NumericDataPoint]: Iterator yielding (index, data point) pairs
func (b NumericBlob) allDataPointsDeltaPackedGorilla(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	// Dispatch on tags before building the closure so the returned iterator
	// captures only the payload slices, not the whole NumericBlob.
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachDeltaPackedGorilla(tsBytes, valBytes, count, yield)
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachDeltaPackedGorillaTagged(tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsDeltaPackedChimp handles Group Varint packed timestamps with Chimp values.
//
// Uses a fused decoder that inlines both Group Varint packed timestamp decoding and
// Chimp XOR value decoding into a single loop, eliminating iter.Pull overhead.
//
// Parameters:
//   - tsBytes: Encoded timestamp data (Group Varint packed delta-of-delta format)
//   - valBytes: Encoded value data (Chimp XOR format)
//   - tagBytes: Encoded tag data (varint strings)
//   - count: Number of data points
//
// Returns:
//   - iter.Seq2[int, NumericDataPoint]: Iterator yielding (index, data point) pairs
func (b NumericBlob) allDataPointsDeltaPackedChimp(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	// Dispatch on tags before building the closure so the returned iterator
	// captures only the payload slices, not the whole NumericBlob.
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachDeltaPackedChimp(tsBytes, valBytes, count, yield)
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachDeltaPackedChimpTagged(tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsRawGorilla handles raw timestamps with Gorilla values.
//
// Uses At() for ts (O(1) direct memory access for raw encoding).
// Uses All() for val (Gorilla requires sequential).
// Uses fused gorilla+tag decoder when tags are enabled to eliminate iter.Pull.
//
// Performance: ~400 ns/op for 10 points (30-50% faster than generic fallback).
//
// Parameters:
//   - tsBytes: Encoded timestamp data (raw format)
//   - valBytes: Encoded value data (Gorilla XOR format)
//   - tagBytes: Encoded tag data (varint strings)
//   - count: Number of data points
//
// Returns:
//   - iter.Seq2[int, NumericDataPoint]: Iterator yielding (index, data point) pairs
func (b NumericBlob) allDataPointsRawGorilla(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	var tsDecoder encoding.ColumnarDecoder[int64]

	engine := b.Engine()
	if b.sameByteOrder {
		tsDecoder = ienc.NewTimestampRawUnsafeDecoder(engine)
	} else {
		tsDecoder = ienc.NewTimestampRawDecoder(engine)
	}

	// Dispatch on tags before building the closure so the returned iterator
	// captures only the decoder and payload slices, not the whole NumericBlob.
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachRawGorilla(tsDecoder, tsBytes, valBytes, count, yield)
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachRawGorillaTagged(tsDecoder, tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsRawChimp handles raw timestamps with Chimp values.
//
// Uses At() for ts (O(1) direct memory access for raw encoding).
// Uses All() for val (Chimp requires sequential).
// Uses fused chimp+tag decoder when tags are enabled to eliminate iter.Pull.
//
// Parameters:
//   - tsBytes: Encoded timestamp data (raw format)
//   - valBytes: Encoded value data (Chimp XOR format)
//   - tagBytes: Encoded tag data (varint strings)
//   - count: Number of data points
//
// Returns:
//   - iter.Seq2[int, NumericDataPoint]: Iterator yielding (index, data point) pairs
func (b NumericBlob) allDataPointsRawChimp(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	var tsDecoder encoding.ColumnarDecoder[int64]

	engine := b.Engine()
	if b.sameByteOrder {
		tsDecoder = ienc.NewTimestampRawUnsafeDecoder(engine)
	} else {
		tsDecoder = ienc.NewTimestampRawDecoder(engine)
	}

	// Dispatch on tags before building the closure so the returned iterator
	// captures only the decoder and payload slices, not the whole NumericBlob.
	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachRawChimp(tsDecoder, tsBytes, valBytes, count, yield)
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachRawChimpTagged(tsDecoder, tsBytes, valBytes, tagBytes, count, yield)
	}
}

// allDataPointsMaterialized decodes timestamps and values into scratch slices via
// the slice-decode (DecodeAll) dispatch, then yields them by index. This avoids
// the per-point iter.Pull coroutine overhead of allDataPointsGeneric, and is the
// right trade for value codecs that have a fast batch DecodeAll but no stateful
// fused decoder (e.g. ALP). Works for any timestamp encoding.
func (b NumericBlob) allDataPointsMaterialized(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	ts, vals := b.decodePointColumns(tsBytes, valBytes, count)

	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachDecoded(ts, vals, yield)
		}
	}

	return func(yield func(int, NumericDataPoint) bool) {
		forEachDecodedTagged(ts, vals, tagBytes, yield)
	}
}

// decodePointColumns decodes both columns into new slices of count elements each,
// trimmed to the rows both decodes produced:
// a stream shorter than count must not surface zero-filled timestamps or values from the unwritten tail.
func (b NumericBlob) decodePointColumns(tsBytes, valBytes []byte, count int) ([]int64, []float64) {
	return b.decodePointColumnsInto(tsBytes, valBytes, count, make([]int64, count), make([]float64, count))
}

// decodePointColumnsInto is decodePointColumns into caller-owned buffers of count elements each.
func (b NumericBlob) decodePointColumnsInto(tsBytes, valBytes []byte, count int, ts []int64, vals []float64) ([]int64, []float64) {
	tsProduced := b.decodeTimestampsSlice(tsBytes, count, ts)
	valProduced := b.decodeValuesSlice(valBytes, count, vals)
	n := min(tsProduced, valProduced)

	return ts[:n], vals[:n]
}

// allDataPointsGeneric is the fallback for unsupported encoding combinations (uses iter.Pull).
func (b NumericBlob) allDataPointsGeneric(tsBytes, valBytes, tagBytes []byte, count int) iter.Seq2[int, NumericDataPoint] {
	tsIter := b.decodeTimestamps(tsBytes, count)
	valIter := b.decodeValues(valBytes, count)

	if !b.HasTag() {
		return func(yield func(int, NumericDataPoint) bool) {
			forEachPulled(tsIter, valIter, yield)
		}
	}

	tagIter := b.decodeTags(tagBytes, count)

	return func(yield func(int, NumericDataPoint) bool) {
		forEachPulledTagged(tsIter, valIter, tagIter, yield)
	}
}

// decodeTimestamps selects the optimal timestamp decoder and returns an iterator.
func (b NumericBlob) decodeTimestamps(tsBytes []byte, count int) iter.Seq[int64] {
	switch b.tsEncType {
	case format.TypeRaw:
		engine := b.Engine()
		if b.sameByteOrder {
			decoder := ienc.NewTimestampRawUnsafeDecoder(engine)
			return decoder.All(tsBytes, count)
		}

		decoder := ienc.NewTimestampRawDecoder(engine)

		return decoder.All(tsBytes, count)
	case format.TypeDelta:
		var decoder ienc.TimestampDeltaDecoder

		return decoder.All(tsBytes, count)
	case format.TypeDeltaPacked:
		var decoder ienc.TimestampDeltaPackedDecoder

		return decoder.All(tsBytes, count)
	case format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE:
		// Value-only encodings: header validation rejects them as timestamp encodings.
		fallthrough
	default:
		return func(yield func(int64) bool) {}
	}
}

// decodeValues selects the optimal value decoder and returns an iterator.
func (b NumericBlob) decodeValues(valBytes []byte, count int) iter.Seq[float64] {
	switch b.ValueEncoding() {
	case format.TypeRaw:
		engine := b.Engine()
		if b.sameByteOrder {
			decoder := ienc.NewNumericRawUnsafeDecoder(engine)
			return decoder.All(valBytes, count)
		}

		decoder := ienc.NewNumericRawDecoder(engine)

		return decoder.All(valBytes, count)
	case format.TypeGorilla:
		var decoder ienc.NumericGorillaDecoder
		return decoder.All(valBytes, count)
	case format.TypeChimp:
		decoder := ienc.NewNumericChimpDecoder()
		return decoder.All(valBytes, count)
	case format.TypeALP, format.TypeALPRLE:
		engine := b.Engine()
		decoder := ienc.NewNumericALPDecoder(engine)

		return decoder.All(valBytes, count)
	case format.TypeDelta, format.TypeDeltaPacked:
		// Timestamp-only encodings: header validation rejects them as value encodings.
		fallthrough
	default:
		return func(yield func(float64) bool) {}
	}
}

// decodeTimestampsSlice decodes all timestamps directly into the destination slice.
// dst must have len >= count.
//
// Returns:
//   - int: The number of timestamps actually decoded. May be less than count if data is truncated.
func (b NumericBlob) decodeTimestampsSlice(tsBytes []byte, count int, dst []int64) int {
	switch b.tsEncType {
	case format.TypeRaw:
		engine := b.Engine()
		if b.sameByteOrder {
			decoder := ienc.NewTimestampRawUnsafeDecoder(engine)

			return decoder.DecodeAll(tsBytes, count, dst)
		}

		decoder := ienc.NewTimestampRawDecoder(engine)

		return decoder.DecodeAll(tsBytes, count, dst)
	case format.TypeDelta:
		var decoder ienc.TimestampDeltaDecoder

		return decoder.DecodeAll(tsBytes, count, dst)
	case format.TypeDeltaPacked:
		var decoder ienc.TimestampDeltaPackedDecoder

		return decoder.DecodeAll(tsBytes, count, dst)
	case format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE:
		// Value-only encodings: header validation rejects them as timestamp encodings.
		fallthrough
	default:
		return 0
	}
}

// decodeValuesSlice decodes all values directly into the destination slice.
// dst must have len >= count.
//
// Returns:
//   - int: The number of values actually decoded. May be less than count if data is truncated.
func (b NumericBlob) decodeValuesSlice(valBytes []byte, count int, dst []float64) int {
	switch b.ValueEncoding() {
	case format.TypeRaw:
		engine := b.Engine()
		if b.sameByteOrder {
			decoder := ienc.NewNumericRawUnsafeDecoder(engine)

			return decoder.DecodeAll(valBytes, count, dst)
		}

		decoder := ienc.NewNumericRawDecoder(engine)

		return decoder.DecodeAll(valBytes, count, dst)
	case format.TypeGorilla:
		var decoder ienc.NumericGorillaDecoder

		return decoder.DecodeAll(valBytes, count, dst)
	case format.TypeChimp:
		decoder := ienc.NewNumericChimpDecoder()

		return decoder.DecodeAll(valBytes, count, dst)
	case format.TypeALP, format.TypeALPRLE:
		engine := b.Engine()
		decoder := ienc.NewNumericALPDecoder(engine)

		return decoder.DecodeAll(valBytes, count, dst)
	case format.TypeDelta, format.TypeDeltaPacked:
		// Timestamp-only encodings: header validation rejects them as value encodings.
		fallthrough
	default:
		return 0
	}
}

// decodeTags returns an iterator for tag strings.
// Tags are always encoded the same way regardless of timestamp/value encoding.
func (b NumericBlob) decodeTags(tagBytes []byte, count int) iter.Seq[string] {
	var decoder ienc.TagDecoder
	return decoder.All(tagBytes, count)
}
