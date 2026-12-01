// Package errs defines error variables used across the mebo package.
package errs

import "errors"

var (
	ErrInvalidMagicNumber            = errors.New("invalid magic number in header options")
	ErrInvalidMetricCount            = errors.New("invalid metric count, must be between 0 and 65535")
	ErrInvalidHeaderSize             = errors.New("invalid header size, must be exactly 32 bytes")
	ErrInvalidHeaderFlags            = errors.New("invalid header flags")
	ErrInvalidMetricID               = errors.New("invalid metric ID, must be non-zero")
	ErrInvalidMetricName             = errors.New("invalid metric name")
	ErrInvalidIndexEntrySize         = errors.New("invalid index entry size")
	ErrInvalidNumOfDataPoints        = errors.New("invalid number of data points")
	ErrInvalidTimestampPayloadOffset = errors.New("invalid timestamp payload offset")
	ErrInvalidValuePayloadOffset     = errors.New("invalid value payload offset")
	ErrInvalidTagPayloadOffset       = errors.New("invalid tag payload offset")
	ErrInvalidIndexOffsets           = errors.New("invalid index offsets, must be non-decreasing")
	ErrMetricCountExceeded           = errors.New("metric count exceeded the declared count in header")
	ErrMetricAlreadyStarted          = errors.New("metric already started, call EndMetric first")
	ErrNoMetricStarted               = errors.New("no metric started, call StartMetric first")
	ErrMetricNotEnded                = errors.New("cannot finish: there is an unended metric, call EndMetric before Finish")
	ErrNoMetricsAdded                = errors.New("no metrics added to encoder")
	ErrTooManyDataPoints             = errors.New("too many data points, exceeds claimed count")
	ErrNoDataPointsAdded             = errors.New("no data points added, add at least one data point before ending the metric")
	ErrOffsetOutOfRange              = errors.New("offset out of range, too many data points")
	ErrDataPointCountMismatch        = errors.New("data point count mismatch")
	ErrHashCollision                 = errors.New("hash collision detected")
	ErrHashMismatch                  = errors.New("hash mismatch")
	ErrInvalidMetricNamesPayload     = errors.New("invalid metric names payload")
	ErrInvalidMetricNamesCount       = errors.New("invalid metric names count")
	ErrMixedIdentifierMode           = errors.New("cannot mix StartMetricID and StartMetricName in the same encoder")
	ErrInvalidSharedTimestampTable   = errors.New("invalid shared timestamp table")
	ErrInvalidReservedBytes          = errors.New("non-zero reserved bytes")
	ErrIndexEntryOverflow            = errors.New("extended index entry field exceeds platform int range")
	ErrBlobSizeExceedsLimit          = errors.New("blob size exceeds maximum uint32 limit for header offsets")
	ErrEmptyBlobSet                  = errors.New("cannot create blob set with empty blobs")
	ErrInvalidTimestampData          = errors.New("invalid timestamp data")
	ErrDataSizeMismatch              = errors.New("data size mismatch")
	ErrUnsupportedEncoding           = errors.New("unsupported encoding type")
	ErrUnsupportedCompression        = errors.New("unsupported compression type")
	ErrHeaderOffsetOverflow          = errors.New("header offset exceeds platform int range")
	ErrDecompressedSizeExceedsLimit  = errors.New("decompressed size exceeds limit")
	ErrInvalidALPScheme              = errors.New("invalid ALP scheme byte")
	// ErrInvalidALPColumn indicates an ALP column whose body is shorter than
	// its header-declared layout, or whose header fields are out of range.
	ErrInvalidALPColumn = errors.New("invalid ALP column")

	// ErrMetricNamesUnavailable indicates WithMetricNames() was combined with
	// StartMetricID — names cannot be stored when metrics are identified by raw ID.
	ErrMetricNamesUnavailable = errors.New("metric names unavailable in ID mode")
	// ErrMetricNamesExtentMismatch indicates the header's IndexOffset disagrees
	// with the encoded metric-names extent (strip / decode validation).
	ErrMetricNamesExtentMismatch = errors.New("metric names extent mismatch")
	// ErrDuplicateMetricName indicates the same metric name appears twice in one
	// blob — rejected at decode/open after hash verification.
	ErrDuplicateMetricName = errors.New("duplicate metric name in blob")
	// ErrUnsortedIndex indicates a V2/V2Ext index whose MetricIDs are not in
	// non-descending order — strictly-decreasing pairs are rejected, since
	// lookups depend on sortedness, while equal adjacent IDs (a legitimate
	// collision) are accepted.
	ErrUnsortedIndex = errors.New("index entries not in non-descending MetricID order")
	// ErrTooManyMetricNames indicates more than 65535 metrics when a names
	// payload is required — the names count is stored as a uint16, which caps
	// the metric count at 65535 whenever the payload is present.
	ErrTooManyMetricNames = errors.New("too many metric names, exceeds 65535 when names payload required")
	// ErrCollisionNotSupported indicates an ID-keyed consumer was given collided
	// input it cannot represent — two different names would collapse onto the
	// same key in an ID-keyed map, so the operation cannot proceed.
	ErrCollisionNotSupported = errors.New("hash collision not supported by this operation")
	// ErrMetricNotFound indicates that no blob of the requested kind holds the metric an operation was asked for.
	ErrMetricNotFound = errors.New("metric not found")
	// ErrInvalidExtractOption indicates an option an extraction cannot follow:
	// a nil option, encoder options of the other blob kind, tags turned off over a source that has them,
	// or a start time the blob header cannot store.
	ErrInvalidExtractOption = errors.New("invalid extract option")
)
