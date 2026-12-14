package blob

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/cespare/xxhash/v2"

	"github.com/arloliu/mebo/encoding"
	"github.com/arloliu/mebo/errs"
	"github.com/arloliu/mebo/format"
	"github.com/arloliu/mebo/internal/collision"
	ienc "github.com/arloliu/mebo/internal/encoding"
	"github.com/arloliu/mebo/internal/options"
	"github.com/arloliu/mebo/internal/pool"
	"github.com/arloliu/mebo/section"
)

// metricIdentifierMode defines how metrics are identified in the encoder.
// Once the first metric is added, the mode is locked for the entire encoder lifecycle.
type metricIdentifierMode uint8

const (
	// modeUndefined indicates no metrics have been added yet, mode not determined.
	modeUndefined metricIdentifierMode = iota

	// modeUserID indicates user provides metric IDs via StartMetricID().
	// In this mode:
	// - User is responsible for providing unique IDs
	// - No collision handling (duplicate IDs return errors)
	// - No metric names tracking (performance optimization)
	// - No metric names payload in blob
	modeUserID

	// modeNameManaged indicates mebo manages metric IDs via StartMetricName().
	// In this mode:
	// - Metric names are hashed to IDs automatically
	// - Collision detection and handling enabled
	// - Metric names payload included if collision detected
	// - Full collision tracker allocated
	modeNameManaged

	// maxBlobBytes is the largest blob size that can be represented by uint32 header offsets.
	// On 64-bit: math.MaxUint32 (~4 GB); on 32-bit: math.MaxInt32 (~2 GB).
	// This mirrors section.maxSafeUint32 and is optimized away by the compiler on 64-bit.
	maxBlobBytes = math.MaxUint32 & math.MaxInt

	// maxCachedSliceSize is the maximum size of cached slices for AddFromRows operations.
	// This prevents excessive memory usage when processing very large metrics by batching
	// the data transformation in chunks. The value is chosen to balance performance and
	// memory efficiency:
	// - 512 × 8 bytes = 4096 bytes for int64/float64 slices (one memory page)
	// - 512 × 16 bytes ≈ 8192 bytes for string slices (typical string header size)
	// Metrics with more than 512 data points will be processed in multiple batches.
	maxCachedSliceSize = 512
)

// NumericEncoder encodes float values into the binary blob format.
//
// It supports various encoding and compression schemes for both timestamps and values,
// as well as different endianness options.
//
// Note: The NumericEncoder is NOT thread-safe. Each encoder instance should be used by a single goroutine at a time.
//
// Note: The NumericEncoder is NOT reusable. After calling Finish, a new encoder must be created for further encoding.
type NumericEncoder struct {
	*NumericEncoderConfig

	valEncoder encoding.ColumnarEncoder[float64]
	tsEncoder  encoding.ColumnarEncoder[int64]
	tagEncoder encoding.ColumnarEncoder[string]
	// chimpEnc is valEncoder when the values are Chimp, and nil otherwise:
	// AddDataPoint calls its Write by type, which lets the compiler inline it.
	chimpEnc *ienc.NumericChimpEncoder

	curMetricID uint64 // current metric ID being encoded
	claimed     int    // number of data points claimed for the current metric
	curPoints   int    // number of data points added to the current metric
	hasTag      bool   // cached header.Flag.HasTag() for the per-point hot path

	// Encoder state tracking: groups related fields for better cache locality.
	// Each encoderState (24 bytes) keeps related fields together (lastOffset, offset, length),
	// ensuring they're loaded in a single cache line access.
	// The three states are sequential (72 bytes total), making them prefetcher-friendly when
	// accessed in sequence during EndMetric()'s hot path.
	ts  encoderState // timestamp encoder state (24 bytes)
	val encoderState // value encoder state (24 bytes)
	tag encoderState // tag encoder state (24 bytes)

	// Collision detection - mode-specific optimization:
	// - ID mode (modeUserID): Only usedIDs is allocated for simple duplicate detection
	// - Name mode (modeNameManaged): Only collisionTracker is allocated for full collision handling
	// This avoids unnecessary memory allocation and improves performance in ID mode.
	collisionTracker *collision.Tracker  // Tracks metric names (Name mode only)
	usedIDs          map[uint64]struct{} // Tracks IDs for duplicates (ID mode only)

	// Mode tracking - determines identifier strategy (ID vs Name)
	identifierMode metricIdentifierMode // Locked after first StartMetric call

	// Header immutability - track pending changes to apply in Finish()
	// This keeps the original header immutable for future stateless encoder pattern
	hasCollision    bool // Set when hash collision detected, applied to cloned header in Finish()
	hasNonEmptyTags bool // Set when any non-empty tag is written, used to optimize empty-tag-only blobs

	// Reusable slices for AddFromRows - cached across multiple metrics to reduce pool overhead
	// These slices are:
	// - Allocated lazily on first AddFromRows call
	// - Reused across multiple metrics (grown if needed)
	// - Returned to pool only once in Finish()
	cachedTimestamps []int64
	cachedValues     []float64
	cachedTags       []string
	// Cleanup functions for returning slices to pool
	cleanupTS  func()
	cleanupVal func()
	cleanupTag func()
}

// tsGroup represents a group of metrics sharing identical timestamp sequences.
type tsGroup struct {
	canonicalIdx int   // index in indexEntries of the canonical metric
	sharedIdxs   []int // indices of metrics sharing the canonical's timestamps
}

// encoderState tracks offset and length state for a single encoder (timestamp, value, or tag).
// This struct is small enough to be a cache-friendly struct (24 bytes) that can be inlined by the Go compiler.
type encoderState struct {
	lastOffset int // offset of last metric end (for delta calculation in index entries)
	offset     int // current offset in uncompressed data (byte position where current metric starts)
	length     int // total count of items encoded so far (accumulated across all metrics)
}

// delta returns the offset delta from the last metric.
// This is used to calculate index entry offset deltas.
func (s *encoderState) delta() int {
	return s.offset - s.lastOffset
}

// updateLast updates lastOffset to current offset after ending a metric.
func (s *encoderState) updateLast() {
	s.lastOffset = s.offset
}

// update updates the state with new offset and length values.
func (s *encoderState) update(offset int, length int) {
	s.offset = offset
	s.length = length
}

// cloneHeader creates a shallow copy of the encoder's header for immutability.
// This allows Finish() to compute final header fields without mutating the original.
// The 32-byte copy cost is negligible compared to compression/encoding work.
func (e *NumericEncoder) cloneHeader() *section.NumericHeader {
	cloned := *e.header // Shallow copy (32 bytes)
	return &cloned
}

// MaxDataPoints returns the maximum number of data points a single metric can hold
// safely without overflowing the offset index. This limit depends on the
// uncompressed byte size of the chosen encoding combinations.
//
// For V1 layout, offset deltas are validated in EndMetric() against uint16 range.
// This method allows callers to fail fast before encoding data that would be rejected.
// For V2 layout, the encoder auto-upgrades to uint32 offsets, so the count limit is
// widened to uint32. The final blob is still capped by uint32 header offsets, so this
// method returns a theoretical per-metric count ceiling rather than a guarantee that
// every payload shape will fit in a finished blob.
//
// The V1 limit assumes worst-case encoded sizes for timestamps and values.
// Tags are variable-length and not bounded, so a tagged metric can still
// overflow the tag offset delta below this count.
//
// Returns:
//   - int: Maximum data points per metric for the current encoding configuration
func (e *NumericEncoder) MaxDataPoints() int {
	if e.layoutVersion >= 2 {
		return section.NumericMaxCount
	}

	tsEnc := e.header.Flag.TimestampEncoding()
	tsBytes := 10 // Delta: a zigzag delta-of-delta varint takes up to 10 bytes
	switch tsEnc {
	case format.TypeRaw:
		tsBytes = 8
	case format.TypeDeltaPacked:
		tsBytes = 9 // Max 33 bytes per 4 values (control byte + 4 × 8) -> ~8.25
	case format.TypeDelta, format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE:
		// Delta keeps the bound above;
		// the encoder config rejects the value-only encodings as timestamp encodings.
		fallthrough
	default:
	}

	valEnc := e.header.Flag.ValueEncoding()
	valBytes := 10 // Gorilla worst case is 77 bits, Chimp 75 bits; ALP is at most ~9 bytes, and ALP-RLE never exceeds ALP
	if valEnc == format.TypeRaw {
		valBytes = 8
	}

	maxBytes := max(tsBytes, valBytes)

	return section.NumericMaxOffset / maxBytes
}

// NewNumericEncoder creates a new NumericEncoder with the given start time.
//
// The encoder will grow dynamically as metrics are added, up to MaxMetricCount (65536).
//
// Parameters:
//   - blobTS: Timestamp for the entire blob, used as sorting key for all blobs in the same series
//   - opts: Optional encoding configuration (endianness, compression, encoding types, etc.)
//
// Returns:
//   - *NumericEncoder: New encoder instance ready for metric encoding
//   - error: Configuration error if invalid options provided
func NewNumericEncoder(blobTS time.Time, opts ...NumericEncoderOption) (*NumericEncoder, error) {
	// Create base configuration
	config := NewNumericEncoderConfig(blobTS)

	encoder := &NumericEncoder{
		NumericEncoderConfig: config,
		identifierMode:       modeUndefined,
		collisionTracker:     nil, // lazy creation
		usedIDs:              nil, // lazy creation
	}

	// Apply options to base config
	if err := options.Apply(config, opts...); err != nil {
		return nil, err
	}

	enc := encoder.header.Flag.ValueEncoding()
	switch enc {
	case format.TypeRaw:
		encoder.valEncoder = ienc.NewNumericRawEncoder(encoder.engine)
	case format.TypeGorilla:
		encoder.valEncoder = ienc.NewNumericGorillaEncoder()
	case format.TypeChimp:
		encoder.chimpEnc = ienc.NewNumericChimpEncoder()
		encoder.valEncoder = encoder.chimpEnc
	case format.TypeALP:
		encoder.valEncoder = ienc.NewNumericALPEncoder(encoder.engine)
	case format.TypeALPRLE:
		encoder.valEncoder = ienc.NewNumericALPRLEEncoder(encoder.engine)
	case format.TypeDelta, format.TypeDeltaPacked:
		return nil, fmt.Errorf("%w: %s encoding is not supported for values", errs.ErrUnsupportedEncoding, enc.String())
	default:
		return nil, fmt.Errorf("%w: invalid value encoding %s", errs.ErrUnsupportedEncoding, enc.String())
	}

	enc = encoder.header.Flag.TimestampEncoding()
	switch enc {
	case format.TypeRaw:
		encoder.tsEncoder = ienc.NewTimestampRawEncoder(encoder.engine)
	case format.TypeDelta:
		encoder.tsEncoder = ienc.NewTimestampDeltaEncoder()
	case format.TypeDeltaPacked:
		encoder.tsEncoder = ienc.NewTimestampDeltaPackedEncoder()
	case format.TypeGorilla, format.TypeChimp, format.TypeALP, format.TypeALPRLE:
		return nil, fmt.Errorf("%w: %s encoding is not supported for timestamps", errs.ErrUnsupportedEncoding, enc.String())
	default:
		return nil, fmt.Errorf("%w: invalid timestamp encoding %s", errs.ErrUnsupportedEncoding, enc.String())
	}

	encoder.tagEncoder = ienc.NewTagEncoder(encoder.engine)
	encoder.hasTag = encoder.header.Flag.HasTag()

	if err := encoder.setCodecs(*encoder.header); err != nil {
		return nil, err
	}

	return encoder, nil
}

// StartMetricID begins encoding a new metric with the specified unique identifier and number of data points.
//
// The metricID should be a unique unsigned 64-bit integer.
// If the application does not have a predefined metric ID,
// it can use mebo.MetricID to hash the metric name string.
//
// This method is exclusive with StartMetricName. Once StartMetricID is called, all subsequent
// metrics must also use StartMetricID. Attempting to mix with StartMetricName will return
// ErrMixedIdentifierMode.
//
// In ID mode, the encoder uses optimized duplicate detection (no collision tracker overhead).
//
// If WithMetricNames() was set on this encoder, ID mode is unavailable — this
// method always returns ErrMetricNamesUnavailable, checked before any other
// validation, since ID mode never tracks metric names and there would be
// nothing for that option to apply to.
//
// Parameters:
//   - metricID: Unique 64-bit metric identifier (must be non-zero)
//   - numOfDataPoints: Expected number of data points (1 to MaxDataPoints())
//
// Returns:
//   - error: ErrMetricNamesUnavailable, ErrMetricAlreadyStarted, ErrMixedIdentifierMode,
//     ErrInvalidMetricID, ErrInvalidNumOfDataPoints, ErrMetricCountExceeded, or
//     ErrHashCollision on duplicate ID
func (e *NumericEncoder) StartMetricID(metricID uint64, numOfDataPoints int) error {
	// WithMetricNames() is a name-mode-only option — ID mode never tracks
	// names, so reject immediately, before any other check, mode lock, or
	// tracker mutation. This takes precedence over every other rejection.
	if e.storeMetricNames {
		return errs.ErrMetricNamesUnavailable
	}

	if e.curMetricID != 0 {
		return fmt.Errorf("%w: metric ID %d is already started", errs.ErrMetricAlreadyStarted, e.curMetricID)
	}

	// Check mode exclusivity - cannot mix ID mode with Name mode
	if e.identifierMode == modeNameManaged {
		return fmt.Errorf("%w: cannot use StartMetricID after StartMetricName", errs.ErrMixedIdentifierMode)
	}

	if metricID == 0 {
		return errs.ErrInvalidMetricID
	}

	if numOfDataPoints <= 0 || numOfDataPoints > e.MaxDataPoints() {
		return fmt.Errorf("%w: max %d for current encoding", errs.ErrInvalidNumOfDataPoints, e.MaxDataPoints())
	}

	if len(e.indexEntries) >= MaxMetricCount {
		return fmt.Errorf("%w: metric count exceeded: max %d", errs.ErrMetricCountExceeded, MaxMetricCount)
	}

	// In ID mode, use simple map for duplicate detection, is much lighter than collision tracker
	if e.usedIDs == nil {
		e.usedIDs = make(map[uint64]struct{})
	}

	if _, exists := e.usedIDs[metricID]; exists {
		return fmt.Errorf("%w: metric ID 0x%016x already used", errs.ErrHashCollision, metricID)
	}
	e.usedIDs[metricID] = struct{}{}

	// Lock ID mode only once the call is accepted, so a rejected call leaves
	// the encoder free to use StartMetricName instead.
	e.identifierMode = modeUserID

	return e.startMetric(metricID, numOfDataPoints)
}

// startMetric is the internal method that actually starts a metric.
// It does NOT do collision checking - caller is responsible for that.
func (e *NumericEncoder) startMetric(metricID uint64, numOfDataPoints int) error {
	// Capture current encoder state
	e.ts.update(e.tsEncoder.Size(), e.tsEncoder.Len())
	e.val.update(e.valEncoder.Size(), e.valEncoder.Len())
	e.tag.update(e.tagEncoder.Size(), e.tagEncoder.Len())

	// Set current metric state
	e.curMetricID = metricID
	e.claimed = numOfDataPoints
	e.curPoints = 0

	return nil
}

// StartMetricName begins encoding a new metric with the specified name and number of data points.
//
// The metric name string will be hashed to an unsigned 64-bit integer using xxHash64.
// This method performs collision detection by tracking all metric names added to the blob.
// If a hash collision is detected (different name, same hash), it automatically enables
// the metric names payload to handle the collision. This is NOT an error - mebo can
// handle collisions when metric names are available.
//
// If the application already has a unique metric ID, it should use StartMetricID instead
// to avoid the overhead of hashing and collision detection.
//
// This method is exclusive with StartMetricID.
// Once StartMetricName is called, all subsequent metrics must also use StartMetricName.
// Attempting to mix with StartMetricID will return ErrMixedIdentifierMode.
//
// Parameters:
//   - metricName: Metric name string (must be non-empty)
//   - numOfDataPoints: Expected number of data points (1 to MaxDataPoints())
//
// Returns:
//   - error: ErrMetricAlreadyStarted, ErrMixedIdentifierMode, ErrInvalidMetricName,
//     ErrInvalidNumOfDataPoints, ErrMetricCountExceeded, or ErrTooManyMetricNames
//     when the names payload is required and the blob already holds 65535 metrics
func (e *NumericEncoder) StartMetricName(metricName string, numOfDataPoints int) error {
	if e.curMetricID != 0 {
		return fmt.Errorf("%w: metric ID %d is already started", errs.ErrMetricAlreadyStarted, e.curMetricID)
	}

	// Check mode exclusivity - cannot mix Name mode with ID mode
	if e.identifierMode == modeUserID {
		return fmt.Errorf("%w: cannot use StartMetricName after StartMetricID", errs.ErrMixedIdentifierMode)
	}

	// ---------------------------------------------------------------------
	// PREFLIGHT: validate and probe WITHOUT mutating any state, so a
	// rejection here leaves the encoder fully unchanged and recoverable.
	// ---------------------------------------------------------------------
	if numOfDataPoints <= 0 || numOfDataPoints > e.MaxDataPoints() {
		return fmt.Errorf("%w: max %d for current encoding", errs.ErrInvalidNumOfDataPoints, e.MaxDataPoints())
	}

	// Validate name length before hashing or probing, and regardless of
	// whether names will actually be written to the payload (WithMetricNames
	// only controls whether names are STORED, not whether they must be
	// well-formed). Checking here — before any state mutation — keeps
	// rejection atomic: without this, an oversized name would only surface
	// from metadata.EncodeMetricNames inside Finish, after the rest of the
	// blob has already been encoded.
	if len(metricName) > MaxMetricNameLength {
		return fmt.Errorf("%w: metric name length %d exceeds maximum %d bytes", errs.ErrInvalidMetricName, len(metricName), MaxMetricNameLength)
	}

	metricID, err := metricIDForName(metricName)
	if err != nil {
		return err
	}

	// Read-only duplicate-name and prospective-collision detection.
	var prospectiveCollision bool
	if e.collisionTracker != nil {
		dupName, prospective, err := e.collisionTracker.Probe(metricName, metricID)
		if err != nil {
			return err // ErrInvalidMetricName (empty name)
		}
		if dupName {
			return fmt.Errorf("%w: metric name %q already added", errs.ErrMetricAlreadyStarted, metricName)
		}
		prospectiveCollision = prospective
	} else if metricName == "" {
		return errs.ErrInvalidMetricName
	}

	// Whether the names payload will be required once this metric is added:
	// numeric WithMetricNames, a prior collision, or a prospective collision
	// from this very name. (Text default mode is handled in the text encoder.)
	namesRequired := e.storeMetricNames || e.hasCollision || prospectiveCollision

	// Overall metric-count ceiling (names not required → 65536 allowed).
	if len(e.indexEntries) >= MaxMetricCount {
		return fmt.Errorf("%w: metric count exceeded: max %d", errs.ErrMetricCountExceeded, MaxMetricCount)
	}
	// Names-payload ceiling: the metric/names count is encoded as a uint16, so it
	// caps at 65535, tighter than MaxMetricCount. Reject the 65536th entry BEFORE
	// any mutation when names are required.
	if namesRequired && len(e.indexEntries) >= MaxMetricNamesCount {
		return fmt.Errorf("%w: max %d when metric names are stored", errs.ErrTooManyMetricNames, MaxMetricNamesCount)
	}

	// ---------------------------------------------------------------------
	// COMMIT: all validation passed — now mutate.
	// ---------------------------------------------------------------------
	if e.identifierMode == modeUndefined {
		e.identifierMode = modeNameManaged
		e.collisionTracker = collision.NewTracker()
	}

	e.collisionTracker.Commit(metricName, metricID)
	if e.collisionTracker.HasCollision() {
		e.hasCollision = true
	}
	e.curMetricName = metricName

	return e.startMetric(metricID, numOfDataPoints)
}

// EndMetric completes the encoding of the current metric and prepares the encoder for the next metric.
//
// This method should be called after all data points have been added via AddDataPoint or AddDataPoints.
// It validates data point counts, creates the index entry, and resets encoder state for the next metric.
//
// Returns:
//   - error: ErrNoMetricStarted, ErrNoDataPointsAdded, ErrDataPointCountMismatch,
//     or ErrOffsetOutOfRange if offset deltas exceed uint16 range
func (e *NumericEncoder) EndMetric() error {
	if e.curMetricID == 0 {
		return errs.ErrNoMetricStarted
	}

	// Validate the data point counts first. Len() does not depend on flushing,
	// and a rejected EndMetric must leave codec state untouched so the caller
	// can add the missing points and retry: flushing a partial DeltaPacked group
	// or an ALP column here would bake it into the stream mid-metric.
	tsEncLen := e.tsEncoder.Len()
	valEncLen := e.valEncoder.Len()
	var tagEncLen int
	if e.header.Flag.HasTag() {
		tagEncLen = e.tagEncoder.Len()
	}

	curTsLen := tsEncLen - e.ts.length
	curValLen := valEncLen - e.val.length
	curTagLen := tagEncLen - e.tag.length

	if err := e.validateMetricData(curTsLen, curValLen, curTagLen); err != nil {
		return err
	}

	// For bit-packed encodings (Gorilla, Chimp, ALP, ALP-RLE), flush any pending bits
	// BEFORE calculating sizes, so the sizes include all flushed data.
	// For other encodings, this is a no-op as Bytes() just returns the buffer.
	valEnc := e.header.Flag.ValueEncoding()
	if valEnc == format.TypeGorilla || valEnc == format.TypeChimp || valEnc == format.TypeALP || valEnc == format.TypeALPRLE {
		_ = e.valEncoder.Bytes() // Flush pending bits
	}

	// For Group Varint timestamp encoding (DeltaPacked), flush any pending
	// partial group BEFORE calculating sizes. Without this, pending values would
	// not be included in Size() and would be lost on Reset().
	tsEnc := e.header.Flag.TimestampEncoding()
	if tsEnc == format.TypeDeltaPacked {
		_ = e.tsEncoder.Bytes() // Flush pending group
	}

	tsEncSize := e.tsEncoder.Size()
	valEncSize := e.valEncoder.Size()
	var tagEncSize int
	if e.header.Flag.HasTag() {
		tagEncSize = e.tagEncoder.Size()
	}

	// Calculate offset deltas from last metric - uses encoderState.delta()
	tsOffsetDelta := e.ts.delta()
	valOffsetDelta := e.val.delta()
	tagOffsetDelta := e.tag.delta()

	// V1 only: validate offset deltas within uint16 range.
	// V2 defers validation to Finish() where mode is auto-selected.
	if err := e.validateV1OffsetDeltas(tsOffsetDelta, valOffsetDelta, tagOffsetDelta); err != nil {
		return err
	}

	// Create index entry and store offset deltas
	entry := section.NewNumericIndexEntry(e.curMetricID, curTsLen)
	entry.TimestampOffset = tsOffsetDelta
	entry.ValueOffset = valOffsetDelta
	// Only set tag offset if tag support is enabled
	if e.header.Flag.HasTag() {
		entry.TagOffset = tagOffsetDelta
	}
	e.addEntryIndex(entry)

	// Record the metric name in lockstep with the index entry so the names
	// payload can be permuted together with entries in sortEntriesByMetricID —
	// this keeps names from desyncing from their index entries after a sort.
	// Only in name mode (collisionTracker allocated).
	if e.collisionTracker != nil {
		e.metricNames = append(e.metricNames, e.curMetricName)
		e.curMetricName = ""
	}

	// Update last offsets for next metric - uses encoderState.updateLast()
	e.ts.updateLast()
	e.val.updateLast()
	e.tag.updateLast()

	// Update accumulated state for next metric
	e.ts.update(tsEncSize, tsEncLen)
	e.val.update(valEncSize, valEncLen)
	e.tag.update(tagEncSize, tagEncLen)

	// Reset encoder internal states for next metric
	e.tsEncoder.Reset()
	e.valEncoder.Reset()
	e.tagEncoder.Reset()

	// Reset current metric state
	e.curMetricID = 0
	e.claimed = 0

	return nil
}

func (e *NumericEncoder) validateMetricData(curTsLen int, curValLen int, curTagLen int) error {
	// Ensure at least one data point was added
	if curTsLen == 0 || curValLen == 0 {
		return errs.ErrNoDataPointsAdded
	}

	// Ensure timestamp and value counts match
	if curTsLen != curValLen {
		return fmt.Errorf("%w: %d timestamps, %d values", errs.ErrDataPointCountMismatch, curTsLen, curValLen)
	}

	// Validate that exactly the claimed number of data points were added
	if curTsLen != e.claimed {
		return fmt.Errorf("%w: claimed %d, got %d", errs.ErrDataPointCountMismatch, e.claimed, curTsLen)
	}

	// Tag count must match data point count (tags can be empty strings) - only check if tags are enabled
	if e.header.Flag.HasTag() && curTagLen != e.claimed {
		return fmt.Errorf("%w: claimed %d, got %d tags", errs.ErrDataPointCountMismatch, e.claimed, curTagLen)
	}

	return nil
}

// validateV1OffsetDeltas checks that offset deltas fit in uint16 range for V1 layout.
// For V2+, this is a no-op since the encoder auto-upgrades to extended format in Finish().
func (e *NumericEncoder) validateV1OffsetDeltas(tsDelta, valDelta, tagDelta int) error {
	if e.layoutVersion >= 2 {
		return nil
	}

	if tsDelta > section.NumericMaxOffset ||
		valDelta > section.NumericMaxOffset ||
		tagDelta > section.NumericMaxOffset {
		return fmt.Errorf("%w: timestamp_delta=%d, value_delta=%d, tag_delta=%d (max=%d)",
			errs.ErrOffsetOutOfRange, tsDelta, valDelta, tagDelta, section.NumericMaxOffset)
	}

	return nil
}

// selectIndexFormat determines the index entry format based on layout version and data ranges.
//
// Returns:
//   - magic: Magic number for the header (0xEA10 for V1, 0xEA20/0xEA30 for V2)
//   - entrySize: Byte size of each index entry (16 or 32)
func (e *NumericEncoder) selectIndexFormat() (magic uint16, entrySize int) {
	if e.layoutVersion < 2 {
		return section.MagicNumericV1Opt, section.NumericIndexEntrySize
	}

	// V2: scan entries to decide compact (16B) vs extended (32B).
	// Extended is needed when any offset delta exceeds uint16 or any count exceeds uint16.
	for i := range e.indexEntries {
		entry := &e.indexEntries[i]
		if entry.TimestampOffset > section.NumericMaxOffset ||
			entry.ValueOffset > section.NumericMaxOffset ||
			entry.TagOffset > section.NumericMaxOffset ||
			entry.Count > math.MaxUint16 {
			return section.MagicNumericV2ExtOpt, section.NumericExtIndexEntrySize
		}
	}

	return section.MagicNumericV2Opt, section.NumericIndexEntrySize
}

// writeIndexEntries writes all index entries to the blob buffer using the appropriate
// serialization method for the selected entry size (16B compact or 32B extended).
func (e *NumericEncoder) writeIndexEntries(blob []byte, offset, entrySize int) {
	if entrySize == section.NumericExtIndexEntrySize {
		for i, entry := range e.indexEntries {
			entry.WriteToSlice32(blob, offset+i*entrySize, e.engine)
		}
	} else {
		for i, entry := range e.indexEntries {
			entry.WriteToSlice(blob, offset+i*entrySize, e.engine)
		}
	}
}

// validateBlobSize ensures the assembled blob fits in uint32 header offsets.
func validateBlobSize(blobSize int) error {
	if blobSize > maxBlobBytes {
		return fmt.Errorf("%w: computed %d bytes", errs.ErrBlobSizeExceedsLimit, blobSize)
	}

	return nil
}

// Finish finalizes the encoding process and returns the complete byte slice representing all encoded metrics.
//
// This method compresses all payloads, builds the header with final offsets, assembles the index entries,
// and produces the complete binary blob. After calling Finish, the encoder cannot be reused and a new
// encoder must be created for further encoding.
//
// Returns:
//   - []byte: Complete encoded blob with header, index entries, and compressed payloads
//   - error: ErrMetricNotEnded if a metric was started but not ended, ErrNoMetricsAdded if no metrics
//     were added, ErrBlobSizeExceedsLimit if the blob would not fit uint32 offsets,
//     or compression errors (ErrDecompressedSizeExceedsLimit for a payload over 128 MiB uncompressed)
func (e *NumericEncoder) Finish() ([]byte, error) {
	return e.finishAppend(nil)
}

// FinishInto finalizes the encoding process like Finish, but appends the
// encoded blob to dst instead of allocating a fresh slice, and returns the
// extended slice. The contents of dst up to len(dst) are preserved; the blob
// occupies the appended region. If dst has sufficient capacity, no allocation
// occurs — this avoids the dominant allocation of the encode path when
// callers reuse a buffer across blobs (e.g. dst = dst[:0] between encodes).
//
// The returned slice must not be reused for another blob while a decoder
// still references its contents.
//
// Returns:
//   - []byte: dst with the complete encoded blob appended
//   - error: dst unchanged plus ErrMetricNotEnded, ErrNoMetricsAdded, or
//     compression errors (same conditions as Finish)
func (e *NumericEncoder) FinishInto(dst []byte) ([]byte, error) {
	return e.finishAppend(dst)
}

// appendBlobRegion extends dst by blobSize bytes, reallocating only when the
// capacity is insufficient. Returns the extended slice and the writable
// region for the blob.
func appendBlobRegion(dst []byte, blobSize int) (full, blob []byte) {
	start := len(dst)
	if cap(dst)-start >= blobSize {
		full = dst[: start+blobSize : cap(dst)]
	} else {
		full = make([]byte, start+blobSize)
		copy(full, dst)
	}

	return full, full[start:]
}

// namesPayloadRequired reports whether the finished blob must carry the
// metric names payload: either a hash collision was detected, or the caller
// forced names on via WithMetricNames().
func (e *NumericEncoder) namesPayloadRequired() bool {
	return e.hasCollision || e.storeMetricNames
}

// encodeMetricNamesPayload builds the metric names payload from e.metricNames
// (index order, permuted with the entries by sortEntriesByMetricID), NOT from
// the collision tracker's insertion-order list — using the tracker's list would
// desync names from their index entries after a sort.
//
// Callers must only invoke this when the names payload is required
// (namesPayloadRequired) and the encoder is in name mode.
func (e *NumericEncoder) encodeMetricNamesPayload() ([]byte, error) {
	// Defensive invariant check: in name mode, EndMetric appends to metricNames
	// and indexEntries together (and sortEntriesByMetricID permutes both in
	// lockstep), so the two must always be the same length here. A mismatch
	// would otherwise silently encode a names payload whose count disagrees
	// with the index, surfacing only as a decode-time hash mismatch rather
	// than here, at the point the desync actually occurs.
	if len(e.metricNames) != len(e.indexEntries) {
		return nil, fmt.Errorf("%w: internal state error: %d metric names but %d index entries",
			errs.ErrInvalidMetricNamesCount, len(e.metricNames), len(e.indexEntries))
	}

	payload, err := ienc.EncodeMetricNames(e.metricNames, e.engine)
	if err != nil {
		return nil, fmt.Errorf("failed to encode metric names: %w", err)
	}

	return payload, nil
}

func (e *NumericEncoder) finishAppend(dst []byte) ([]byte, error) {
	// State errors are checked before the teardown below so the encoder stays
	// usable: the caller can end the open metric, or add one, and retry.
	if e.curMetricID != 0 {
		return dst, errs.ErrMetricNotEnded
	}

	// Validate at least one metric was added
	if len(e.indexEntries) == 0 {
		return dst, errs.ErrNoMetricsAdded
	}

	// Return cached slices to pool before any returns (including error paths)
	defer e.releasePooledSlices()

	// Finish encoders regardless of error to release resources
	defer e.tsEncoder.Finish()
	defer e.valEncoder.Finish()
	defer e.tagEncoder.Finish()

	// Clone header to keep original immutable (preparation for stateless encoder pattern)
	// All computed fields will be set on the clone
	finalHeader := e.cloneHeader()

	// Emit the metric names payload when a collision was detected OR the caller
	// forced names on via WithMetricNames(). Collision handling is unconditional
	// and always wins regardless of the option.
	if e.namesPayloadRequired() {
		finalHeader.Flag.SetHasMetricNames(true)
	}

	// Dynamically disable tag support if no non-empty tags were written
	// This optimization saves space and decoding time when all tags are empty
	if finalHeader.Flag.HasTag() && !e.hasNonEmptyTags {
		finalHeader.Flag.WithoutTag()
		// Zero out stale TagOffset deltas stored in index entries so that the decoder's
		// non-decreasing offset validation does not reject the blob. These deltas were
		// accumulated during EndMetric() but now reference a tag payload that won't exist.
		for i := range e.indexEntries {
			e.indexEntries[i].TagOffset = 0
		}
	}

	// Set actual metric count in cloned header now that encoding is complete
	finalHeader.MetricCount = uint32(len(e.indexEntries)) //nolint:gosec // len(indexEntries) <= MaxMetricCount, checked at StartMetric*

	// Sort index entries by MetricID for V2 layout.
	// This enables cache-friendly iteration and binary search lookups in the decoder.
	// Index entries store delta offsets referencing payload data in insertion order,
	// so we must also reorder all payload data to match sorted order.
	rawTsBytes := e.tsEncoder.Bytes()
	rawValBytes := e.valEncoder.Bytes()
	var rawTagBytes []byte
	if finalHeader.Flag.HasTag() {
		rawTagBytes = e.tagEncoder.Bytes()
	}

	if e.layoutVersion >= 2 && !e.sortedByMetricID {
		rawTsBytes, rawValBytes, rawTagBytes = e.sortEntriesByMetricID(rawTsBytes, rawValBytes, rawTagBytes)
	}

	// Detect shared timestamp groups and build dedup payload if opt-in enabled.
	var sharedTable section.SharedTimestampTable
	var sharedTableSize int

	rawTsBytes, sharedTable, sharedTableSize = e.maybeBuildSharedTimestampPayload(rawTsBytes)
	if sharedTableSize > 0 {
		// Set shared timestamps flag bit
		finalHeader.Flag.SetHasSharedTimestamps(true)
	}

	// Select index entry format AFTER sort and dedup have finalized all deltas.
	// Before sorting, the last metric's payload size is not stored in any entry's delta
	// (it's implicit from total payload length). Sorting can move that metric to a
	// non-last position, making its payload size appear as an explicit delta that
	// could overflow uint16 in compact format. Dedup further rewrites timestamp deltas.
	// Selecting format here ensures we see the final delta values.
	magic, entrySize := e.selectIndexFormat()
	if e.layoutVersion >= 2 {
		finalHeader.Flag.Options = (finalHeader.Flag.Options &^ section.MagicNumberMask) | magic
	}

	// Compress timestamp and value payloads
	tsPayload, err := e.tsCodec.Compress(rawTsBytes)
	if err != nil {
		return dst, fmt.Errorf("failed to compress timestamp payload: %w", err)
	}

	valPayload, err := e.valCodec.Compress(rawValBytes)
	if err != nil {
		return dst, fmt.Errorf("failed to compress value payload: %w", err)
	}

	// Only compress tag payload if tag support is enabled
	var tagPayload []byte
	if finalHeader.Flag.HasTag() {
		tagPayload, err = e.tagCodec.Compress(rawTagBytes)
		if err != nil {
			return dst, fmt.Errorf("failed to compress tag payload: %w", err)
		}
	}

	// Encode metric names payload if collision was detected
	// In ID mode, collisionTracker is nil, so we skip this entirely
	var metricNamesPayload []byte
	if e.collisionTracker != nil && finalHeader.Flag.HasMetricNames() {
		metricNamesPayload, err = e.encodeMetricNamesPayload()
		if err != nil {
			return dst, err
		}
		// Update IndexOffset to account for metric names payload (positioned after header)
		finalHeader.IndexOffset = uint32(section.HeaderSize + len(metricNamesPayload)) //nolint:gosec // validateBlobSize below rejects a payload that overflows uint32
	}

	// Calculate exact blob size and validate it fits in uint32 header offsets.
	// If blobSize <= MaxUint32, all header offsets (which are portions of blobSize) also fit in uint32.
	// Index entries offset into the uncompressed payloads instead:
	// those fit too, since Compress refuses input over 128 MiB.
	indexEntriesSize := entrySize * len(e.indexEntries)
	blobSize := section.HeaderSize + len(metricNamesPayload) + indexEntriesSize + sharedTableSize + len(tsPayload) + len(valPayload) + len(tagPayload)
	if err := validateBlobSize(blobSize); err != nil {
		return dst, err
	}

	// Set header payload offsets — safe because blobSize fits in uint32.
	finalHeader.TimestampPayloadOffset = finalHeader.IndexOffset + uint32(indexEntriesSize) + uint32(sharedTableSize) //nolint:gosec // validateBlobSize above caps every payload offset at uint32
	finalHeader.ValuePayloadOffset = finalHeader.TimestampPayloadOffset + uint32(len(tsPayload))                      //nolint:gosec // validateBlobSize above caps every payload offset at uint32
	finalHeader.TagPayloadOffset = finalHeader.ValuePayloadOffset + uint32(len(valPayload))                           //nolint:gosec // validateBlobSize above caps every payload offset at uint32

	// Extend dst by exactly blobSize bytes (allocating only when capacity is
	// insufficient) and assemble the blob in the appended region.
	full, blob := appendBlobRegion(dst, blobSize)
	offset := 0

	// Copy cloned header with all computed fields
	offset += copy(blob[offset:], finalHeader.Bytes())

	// Copy metric names payload (if present)
	if finalHeader.Flag.HasMetricNames() {
		offset += copy(blob[offset:], metricNamesPayload)
	}

	// Write index entries using entry size determined by format selection
	e.writeIndexEntries(blob, offset, entrySize)
	offset += indexEntriesSize

	// Write shared timestamp table (if V2 with sharing)
	if sharedTableSize > 0 {
		offset = sharedTable.WriteToSlice(blob, offset, e.engine)
	}

	// Copy timestamp payload
	offset += copy(blob[offset:], tsPayload)

	// Copy value payload
	offset += copy(blob[offset:], valPayload)

	// Copy tag payload
	copy(blob[offset:], tagPayload)

	return full, nil
}

// releasePooledSlices returns cached slices to their respective pools.
func (e *NumericEncoder) releasePooledSlices() {
	if e.cleanupTS != nil {
		e.cleanupTS()
		e.cleanupTS = nil
	}

	if e.cleanupVal != nil {
		e.cleanupVal()
		e.cleanupVal = nil
	}

	if e.cleanupTag != nil {
		e.cleanupTag()
		e.cleanupTag = nil
	}
}

// maybeBuildSharedTimestampPayload deduplicates shared timestamp sequences when enabled.
// It returns original bytes unchanged when no sharing is detected.
func (e *NumericEncoder) maybeBuildSharedTimestampPayload(rawTsBytes []byte) ([]byte, section.SharedTimestampTable, int) {
	if !e.sharedTimestamps {
		return rawTsBytes, section.SharedTimestampTable{}, 0
	}

	sharedGroups := e.detectSharedTimestamps(rawTsBytes)
	if len(sharedGroups) == 0 {
		return rawTsBytes, section.SharedTimestampTable{}, 0
	}

	dedupTsBytes, sharedTable := e.buildDedupTsPayload(rawTsBytes, sharedGroups)

	return dedupTsBytes, sharedTable, sharedTable.Size()
}

// sortEntriesByMetricID sorts index entries by MetricID for V2 layout and reorders
// all payload data to match. Returns reordered ts, val, and tag byte slices.
//
// Since index entries store delta offsets based on insertion order, we must:
//  1. Convert deltas to absolute offsets and compute segment lengths
//  2. Sort entries by MetricID
//  3. Reassemble payload bytes in sorted order
//  4. Recompute sequential delta offsets
func (e *NumericEncoder) sortEntriesByMetricID(rawTs, rawVal, rawTag []byte) (sortedTs, sortedVal, sortedTag []byte) {
	n := len(e.indexEntries)
	if n <= 1 {
		return rawTs, rawVal, rawTag
	}

	// Step 1: Convert deltas to absolute offsets
	type absEntry struct {
		tsOff, valOff, tagOff int
		tsLen, valLen, tagLen int
	}

	abs := make([]absEntry, n)
	var tsAcc, valAcc, tagAcc int
	for i := range n {
		tsAcc += e.indexEntries[i].TimestampOffset
		valAcc += e.indexEntries[i].ValueOffset
		tagAcc += e.indexEntries[i].TagOffset
		abs[i].tsOff = tsAcc
		abs[i].valOff = valAcc
		abs[i].tagOff = tagAcc
	}

	// Compute lengths from consecutive absolute offsets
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

	// Step 2: Order the entries by MetricID.
	// Two names with one hash give two entries one MetricID, and a lookup resolves to the first of them,
	// so entries with one MetricID must keep the order they were added in.
	// The entry's position is the second sort key, which gives that order with any sort.
	type sortKey struct {
		id  uint64
		pos int
	}

	keys := make([]sortKey, n)
	for i := range n {
		keys[i] = sortKey{id: e.indexEntries[i].MetricID, pos: i}
	}
	slices.SortFunc(keys, func(a, b sortKey) int {
		if c := cmp.Compare(a.id, b.id); c != 0 {
			return c
		}

		return cmp.Compare(a.pos, b.pos)
	})

	sortedEntries := make([]section.NumericIndexEntry, n)
	for i, key := range keys {
		sortedEntries[i] = e.indexEntries[key.pos]
	}

	// Permute the metric-names payload with the same permutation so names
	// stay aligned with their index entries after the sort.
	//
	// ID mode (StartMetricID) never tracks names, so e.metricNames is
	// legitimately empty here even though n > 0 — that is the normal ID-mode
	// case, not a desync, and there is nothing to permute. Name mode is the
	// only mode that populates e.metricNames, and it does so in lockstep with
	// e.indexEntries (see EndMetric), so len(e.metricNames) == n is
	// invariant there; finishAppend's encodeMetricNamesPayload hard-errors
	// before encoding if that invariant is ever violated, so a genuine desync
	// cannot silently ship as corrupt output.
	if len(e.metricNames) > 0 {
		sortedNames := make([]string, n)
		for i, key := range keys {
			sortedNames[i] = e.metricNames[key.pos]
		}
		copy(e.metricNames, sortedNames)
	}

	// Step 3: Reassemble payload bytes in sorted order
	newTs := make([]byte, len(rawTs))
	newVal := make([]byte, len(rawVal))
	var newTag []byte
	if len(rawTag) > 0 {
		newTag = make([]byte, len(rawTag))
	}

	var tsPos, valPos, tagPos int
	for _, key := range keys {
		src := &abs[key.pos]
		copy(newTs[tsPos:], rawTs[src.tsOff:src.tsOff+src.tsLen])
		copy(newVal[valPos:], rawVal[src.valOff:src.valOff+src.valLen])
		if len(rawTag) > 0 {
			copy(newTag[tagPos:], rawTag[src.tagOff:src.tagOff+src.tagLen])
		}

		tsPos += src.tsLen
		valPos += src.valLen
		tagPos += src.tagLen
	}

	// Step 4: Compute new sequential deltas.
	// Data is now contiguous in sorted order, so:
	//   entry[0].delta = 0 (start of payload)
	//   entry[i].delta = entry[i-1].length (each segment follows the previous)
	for i := range n {
		if i == 0 {
			sortedEntries[i].TimestampOffset = 0
			sortedEntries[i].ValueOffset = 0
			sortedEntries[i].TagOffset = 0
		} else {
			prev := &abs[keys[i-1].pos]
			sortedEntries[i].TimestampOffset = prev.tsLen
			sortedEntries[i].ValueOffset = prev.valLen
			sortedEntries[i].TagOffset = prev.tagLen
		}
	}

	copy(e.indexEntries, sortedEntries)

	return newTs, newVal, newTag
}

// detectSharedTimestamps scans all metrics' encoded timestamp byte ranges and groups
// metrics with identical timestamp sequences. Returns nil if no sharing is detected.
//
// Parameters:
//   - allTsBytes: Complete encoded timestamp payload from tsEncoder.Bytes()
//
// Returns:
//   - []tsGroup: Groups with at least one shared metric, or nil if no sharing
func (e *NumericEncoder) detectSharedTimestamps(allTsBytes []byte) []tsGroup {
	metricCount := len(e.indexEntries)
	if metricCount < 2 {
		return nil
	}

	// Compute absolute offsets from delta offsets in index entries
	absOffsets := make([]int, metricCount)
	acc := 0

	for i := range metricCount {
		acc += e.indexEntries[i].TimestampOffset
		absOffsets[i] = acc
	}

	// Compute lengths from consecutive offsets
	tsLengths := make([]int, metricCount)
	for i := range metricCount {
		if i < metricCount-1 {
			tsLengths[i] = absOffsets[i+1] - absOffsets[i]
		} else {
			tsLengths[i] = len(allTsBytes) - absOffsets[i]
		}
	}

	// Group by (hash, length) with bytes.Equal verification
	type hashKey struct {
		hash   uint64
		length int
	}

	seen := make(map[hashKey][]int) // value = candidate indices into groups slice
	groups := make([]tsGroup, 0, metricCount)

	for i := range metricCount {
		start := absOffsets[i]
		end := start + tsLengths[i]
		tsSlice := allTsBytes[start:end]

		h := xxhash.Sum64(tsSlice)
		key := hashKey{hash: h, length: tsLengths[i]}

		if candidateGroupIdxs, exists := seen[key]; exists {
			for _, gIdx := range candidateGroupIdxs {
				canon := groups[gIdx]
				canonStart := absOffsets[canon.canonicalIdx]
				canonEnd := canonStart + tsLengths[canon.canonicalIdx]

				if bytes.Equal(tsSlice, allTsBytes[canonStart:canonEnd]) {
					groups[gIdx].sharedIdxs = append(groups[gIdx].sharedIdxs, i)

					goto nextMetric
				}
			}
		}

		// New unique group
		seen[key] = append(seen[key], len(groups))
		groups = append(groups, tsGroup{canonicalIdx: i})

	nextMetric:
	}

	// Filter to only groups with actual sharing
	var shared []tsGroup
	for i := range groups {
		if len(groups[i].sharedIdxs) > 0 {
			shared = append(shared, groups[i])
		}
	}

	return shared
}

// buildDedupTsPayload builds a deduplicated timestamp payload and updates index entries'
// TimestampOffset deltas. Only canonical metrics' timestamp bytes are included; shared
// metrics' data is removed.
//
// Parameters:
//   - allTsBytes: Original encoded timestamp payload
//   - groups: Shared timestamp groups from detectSharedTimestamps
//
// Returns:
//   - []byte: Deduplicated timestamp payload
//   - section.SharedTimestampTable: Table mapping shared metrics to their canonical metrics
func (e *NumericEncoder) buildDedupTsPayload(allTsBytes []byte, groups []tsGroup) ([]byte, section.SharedTimestampTable) {
	metricCount := len(e.indexEntries)

	// Build absolute offsets and lengths from current delta encoding
	absOffsets := make([]int, metricCount)
	acc := 0

	for i := range metricCount {
		acc += e.indexEntries[i].TimestampOffset
		absOffsets[i] = acc
	}

	tsLengths := make([]int, metricCount)
	for i := range metricCount {
		if i < metricCount-1 {
			tsLengths[i] = absOffsets[i+1] - absOffsets[i]
		} else {
			tsLengths[i] = len(allTsBytes) - absOffsets[i]
		}
	}

	// Mark shared metrics
	isShared := make([]bool, metricCount)
	for _, g := range groups {
		for _, idx := range g.sharedIdxs {
			isShared[idx] = true
		}
	}

	// Estimate deduplicated payload size
	dedupSize := 0
	for i := range metricCount {
		if !isShared[i] {
			dedupSize += tsLengths[i]
		}
	}

	// Build deduplicated tsPayload: only non-shared metrics contribute data
	newTsPayload := make([]byte, 0, dedupSize)
	newAbsOffsets := make([]int, metricCount)
	writePos := 0

	for i := range metricCount {
		newAbsOffsets[i] = writePos

		if !isShared[i] {
			start := absOffsets[i]
			end := start + tsLengths[i]
			newTsPayload = append(newTsPayload, allTsBytes[start:end]...)
			writePos += tsLengths[i]
		}
	}

	// Recompute delta offsets from new absolute offsets
	lastOffset := 0
	for i := range metricCount {
		delta := newAbsOffsets[i] - lastOffset
		e.indexEntries[i].TimestampOffset = delta
		lastOffset = newAbsOffsets[i]
	}

	// Build SharedTimestampTable
	table := section.SharedTimestampTable{
		Groups: make([]section.SharedTimestampGroup, len(groups)),
	}

	for i, g := range groups {
		table.Groups[i] = section.SharedTimestampGroup{
			CanonicalIndex: g.canonicalIdx,
			SharedIndices:  g.sharedIdxs,
		}
	}

	return newTsPayload, table
}

// AddDataPoint adds a single data point to the current started metric being encoded.
//
// Calls to AddDataPoint and AddDataPoints may be mixed for one metric. Data points
// are encoded in call order and, within AddDataPoints, slice order. When callers
// already have data in slices, using AddDataPoints consistently is fastest.
//
// Parameters:
//   - timestamp: Caller-defined timestamp value (e.g. microseconds since Unix epoch).
//     The unit must be consistent across all data points in the blob.
//   - value: Float64 metric value.
//   - tag: Optional tag string (ignored if tag support is not enabled).
//
// Returns:
//   - error: ErrTooManyDataPoints if adding would exceed claimed data point count.
func (e *NumericEncoder) AddDataPoint(timestamp int64, value float64, tag string) error {
	if e.curPoints >= e.claimed {
		return errs.ErrTooManyDataPoints
	}

	e.tsEncoder.Write(timestamp)
	if e.chimpEnc != nil {
		e.chimpEnc.Write(value)
	} else {
		e.valEncoder.Write(value)
	}
	// Only encode tags if tag support is enabled
	if e.hasTag {
		e.tagEncoder.Write(tag)
		// Track if any non-empty tag is written (branchless check for hot path)
		if tag != "" {
			e.hasNonEmptyTags = true
		}
	}

	// Advance only after every write succeeds, so a panic inside Write cannot
	// leave curPoints inflated for a subsequently-recovered encoder.
	e.curPoints++

	return nil
}

// AddDataPoints adds multiple data points to the current started metric being encoded.
//
// Calls to AddDataPoints and AddDataPoint may be mixed for one metric. Data points
// are encoded in call order and, within AddDataPoints, slice order. When callers
// already have data in slices, using AddDataPoints consistently is fastest. The tags
// parameter is optional, but if provided its length must match timestamps and values.
//
// Parameters:
//   - timestamps: Slice of caller-defined timestamp values. The unit must be consistent
//     across all data points in the blob (e.g. microseconds since Unix epoch).
//   - values: Slice of float64 metric values (must have the same length as timestamps).
//   - tags: Optional slice of tag strings (if non-empty, must have the same length as timestamps).
//
// Returns:
//   - error: Length mismatch error if timestamps/values/tags lengths don't match,
//     or ErrTooManyDataPoints if adding would exceed the claimed data point count.
func (e *NumericEncoder) AddDataPoints(timestamps []int64, values []float64, tags []string) error {
	tsLen := len(timestamps)
	valLen := len(values)
	tagLen := len(tags)

	if tsLen != valLen {
		return fmt.Errorf("mismatched lengths: %d timestamps, %d values", tsLen, valLen)
	}
	if tagLen > 0 && tagLen != tsLen {
		return fmt.Errorf("mismatched lengths: %d timestamps, %d tags", tsLen, tagLen)
	}
	if tsLen == 0 {
		return nil // No-op for empty input
	}

	if tsLen > e.claimed-e.curPoints {
		return errs.ErrTooManyDataPoints
	}

	e.tsEncoder.WriteSlice(timestamps)
	e.valEncoder.WriteSlice(values)

	// Only encode tags if tag support is enabled
	if e.hasTag {
		if tagLen > 0 {
			e.tagEncoder.WriteSlice(tags)
			// Track if any non-empty tag exists in the slice
			for _, tag := range tags {
				if tag != "" {
					e.hasNonEmptyTags = true
					break // Early exit once we find one non-empty tag
				}
			}
		} else {
			// If no tags provided, write empty strings for each data point
			emptyTags := make([]string, tsLen)
			e.tagEncoder.WriteSlice(emptyTags)
			// No need to set hasNonEmptyTags - all are empty
		}
	}

	// Advance the point count only after every payload write for this batch
	// (timestamps, values, and tags) has completed, so a panic inside any
	// WriteSlice cannot leave curPoints inflated and corrupt admission control
	// or EndMetric accounting on a subsequently-recovered encoder.
	e.curPoints += tsLen

	return nil
}

// getTimestamps returns a slice for timestamps with at least the requested capacity.
// It lazily allocates from pool on first call, then reuses and grows the same slice
// across multiple AddFromRows calls within the same encoder lifecycle.
// The returned slice is capped at maxCachedSliceSize to prevent excessive memory usage.
func (e *NumericEncoder) getTimestamps(capacity int) []int64 {
	// Cap capacity at maximum to prevent excessive memory usage
	if capacity > maxCachedSliceSize {
		capacity = maxCachedSliceSize
	}

	if e.cachedTimestamps == nil {
		// First call - get from pool
		e.cachedTimestamps, e.cleanupTS = pool.GetInt64Slice(capacity)
		return e.cachedTimestamps
	}

	// Reuse existing slice - grow if needed
	if cap(e.cachedTimestamps) < capacity {
		// Return old slice to pool and get a larger one
		if e.cleanupTS != nil {
			e.cleanupTS()
		}
		e.cachedTimestamps, e.cleanupTS = pool.GetInt64Slice(capacity)
	} else {
		// Reuse existing capacity - just reslice to requested length
		e.cachedTimestamps = e.cachedTimestamps[:capacity]
	}

	return e.cachedTimestamps
}

// getValues returns a slice for float64 values with at least the requested capacity.
// It lazily allocates from pool on first call, then reuses and grows the same slice
// across multiple AddFromRows calls within the same encoder lifecycle.
// The returned slice is capped at maxCachedSliceSize to prevent excessive memory usage.
func (e *NumericEncoder) getValues(capacity int) []float64 {
	// Cap capacity at maximum to prevent excessive memory usage
	if capacity > maxCachedSliceSize {
		capacity = maxCachedSliceSize
	}

	if e.cachedValues == nil {
		// First call - get from pool
		e.cachedValues, e.cleanupVal = pool.GetFloat64Slice(capacity)
		return e.cachedValues
	}

	// Reuse existing slice - grow if needed
	if cap(e.cachedValues) < capacity {
		// Return old slice to pool and get a larger one
		if e.cleanupVal != nil {
			e.cleanupVal()
		}
		e.cachedValues, e.cleanupVal = pool.GetFloat64Slice(capacity)
	} else {
		// Reuse existing capacity - just reslice to requested length
		e.cachedValues = e.cachedValues[:capacity]
	}

	return e.cachedValues
}

// getTags returns a slice for tag strings with at least the requested capacity.
// It lazily allocates from pool on first call, then reuses and grows the same slice
// across multiple AddFromRows calls within the same encoder lifecycle.
// The returned slice is capped at maxCachedSliceSize to prevent excessive memory usage.
func (e *NumericEncoder) getTags(capacity int) []string {
	// Cap capacity at maximum to prevent excessive memory usage
	if capacity > maxCachedSliceSize {
		capacity = maxCachedSliceSize
	}

	if e.cachedTags == nil {
		// First call - get from pool
		e.cachedTags, e.cleanupTag = pool.GetStringSlice(capacity)
		return e.cachedTags
	}

	// Reuse existing slice - grow if needed
	if cap(e.cachedTags) < capacity {
		// Return old slice to pool and get a larger one
		if e.cleanupTag != nil {
			e.cleanupTag()
		}
		e.cachedTags, e.cleanupTag = pool.GetStringSlice(capacity)
	} else {
		// Reuse existing capacity - just reslice to requested length
		e.cachedTags = e.cachedTags[:capacity]
	}

	return e.cachedTags
}

// AddFromRows transforms and adds row-based data points to the current started metric.
//
// This high-performance helper eliminates manual loop overhead by pre-allocating columnar
// buffers and extracting all data in a single pass. It provides 3-5x better performance
// compared to manually calling AddDataPoint in a loop.
//
// For metrics with more than 512 data points, the function automatically processes the data
// in batches to prevent excessive memory usage. This chunking mechanism ensures consistent
// memory footprint regardless of metric size.
//
// The slices are cached within the encoder and reused across multiple AddFromRows calls,
// significantly reducing pool allocation overhead when encoding multiple metrics in a single blob.
//
// The extract function is called once for each row to extract the timestamp, value, and tag.
// For metrics without tags, return an empty string for the tag parameter.
//
// Type Parameters:
//   - T: The row-based data type (any type - structs, pointers, maps, interfaces, etc.)
//
// Parameters:
//   - encoder: The NumericEncoder to add data points to (must have a metric already started)
//   - rows: Slice of row-based data points to add
//   - extract: Function to extract (timestamp, value, tag) from each row
//
// Returns:
//   - error: Returns error if AddDataPoints fails (e.g., too many data points, length mismatches)
//
// Example:
//
//	type Measurement struct {
//	    Timestamp time.Time
//	    Value     float64
//	    Tag       string
//	}
//
//	measurements := []Measurement{
//	    {Timestamp: time.Now(), Value: 42.5, Tag: "host=server1"},
//	    {Timestamp: time.Now(), Value: 43.2, Tag: "host=server1"},
//	}
//	encoder, _ := NewNumericEncoder(time.Now())
//	encoder.StartMetricName("cpu.usage", len(measurements))
//	err := AddFromRows(encoder, measurements, func(m Measurement) (int64, float64, string) {
//	    return m.Timestamp.UnixMicro(), m.Value, m.Tag
//	})
//	encoder.EndMetric()
func AddFromRows[T any](
	encoder *NumericEncoder,
	rows []T,
	extract func(T) (timestamp int64, value float64, tag string),
) error {
	if len(rows) == 0 {
		return nil
	}

	// Reject the whole call up front: batches are added one at a time, so a
	// late rejection would leave the earlier batches in the metric.
	// Subtract rather than add so a huge len(rows) cannot wrap the check.
	if len(rows) > encoder.claimed-encoder.curPoints {
		return errs.ErrTooManyDataPoints
	}

	// Process in batches to prevent excessive memory usage
	// Maximum batch size is maxCachedSliceSize (512 by default)
	for offset := 0; offset < len(rows); offset += maxCachedSliceSize {
		// Calculate batch size (may be smaller for the last batch)
		batchSize := min(len(rows)-offset, maxCachedSliceSize)

		// Get cached slices (sized for this batch)
		timestamps := encoder.getTimestamps(batchSize)
		values := encoder.getValues(batchSize)
		tags := encoder.getTags(batchSize)

		// Extract data for current batch
		batch := rows[offset : offset+batchSize]
		for i, row := range batch {
			timestamps[i], values[i], tags[i] = extract(row)
		}

		// Add batch to encoder
		if err := encoder.AddDataPoints(timestamps, values, tags); err != nil {
			return err
		}
	}

	return nil
}

// AddFromRowsNoTag transforms and adds row-based data points without tags to the current started metric.
//
// This helper is optimized for metrics that don't use tags. It avoids allocating the tag slice
// entirely, providing 5-7x better performance compared to manual loops for tag-less metrics.
// The encoder will handle empty tags internally if tag support is enabled.
//
// For metrics with more than 512 data points, the function automatically processes the data
// in batches to prevent excessive memory usage. This chunking mechanism ensures consistent
// memory footprint regardless of metric size.
//
// The slices are cached within the encoder and reused across multiple AddFromRowsNoTag calls,
// significantly reducing pool allocation overhead when encoding multiple metrics in a single blob.
//
// Type Parameters:
//   - T: The row-based data type (any type - structs, pointers, maps, interfaces, etc.)
//
// Parameters:
//   - encoder: The NumericEncoder to add data points to (must have a metric already started)
//   - rows: Slice of row-based data points to add
//   - extract: Function to extract (timestamp, value) from each row
//
// Returns:
//   - error: Returns error if AddDataPoints fails (e.g., too many data points, length mismatches)
//
// Example:
//
//	type DataPoint struct {
//	    TS  int64
//	    Val float64
//	}
//
//	points := []DataPoint{
//	    {TS: 1609459200000000, Val: 100.5},
//	    {TS: 1609459201000000, Val: 101.2},
//	}
//	encoder, _ := NewNumericEncoder(time.Now())
//	encoder.StartMetricID(mebo.MetricID("metric1"), len(points))
//	err := AddFromRowsNoTag(encoder, points, func(p DataPoint) (int64, float64) {
//	    return p.TS, p.Val
//	})
//	encoder.EndMetric()
func AddFromRowsNoTag[T any](
	encoder *NumericEncoder,
	rows []T,
	extract func(T) (timestamp int64, value float64),
) error {
	if len(rows) == 0 {
		return nil
	}

	// Reject the whole call up front: batches are added one at a time, so a
	// late rejection would leave the earlier batches in the metric.
	// Subtract rather than add so a huge len(rows) cannot wrap the check.
	if len(rows) > encoder.claimed-encoder.curPoints {
		return errs.ErrTooManyDataPoints
	}

	// Process in batches to prevent excessive memory usage
	// Maximum batch size is maxCachedSliceSize (512 by default)
	for offset := 0; offset < len(rows); offset += maxCachedSliceSize {
		// Calculate batch size (may be smaller for the last batch)
		batchSize := min(len(rows)-offset, maxCachedSliceSize)

		// Get cached slices (sized for this batch)
		timestamps := encoder.getTimestamps(batchSize)
		values := encoder.getValues(batchSize)

		// Extract data for current batch (no tag extraction)
		batch := rows[offset : offset+batchSize]
		for i, row := range batch {
			timestamps[i], values[i] = extract(row)
		}

		// Add batch to encoder (nil for tags - encoder handles as empty tags)
		if err := encoder.AddDataPoints(timestamps, values, nil); err != nil {
			return err
		}
	}

	return nil
}
