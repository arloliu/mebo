# Design: extract one metric into single-metric blobs

**Date:** 2026-12-01
**Status:** implemented, numeric and text.
Owner request (2026-12-01): take one metric, by ID or by name, out of a blob or a blob set that holds many,
and write it as blobs that hold that metric alone.
The caller chooses how the points are divided among the output blobs.
The purpose is to lay stored data out again, for example 30-point blobs into 200-point blobs.

The design covers numeric and text metrics.
Numeric was built first; text is designed here with it, so that one contract is reviewed for both.

## Goal

A reader of stored blobs can rewrite one metric's points as a sequence of single-metric blobs:

- at a point count of its choice per blob,
- as one blob for the whole set,
- or with the boundaries the source blobs have.

The output is encoded blob bytes, which `DecodeBlobSet` reads back like any other blob.
A decoded form is not returned, because the readers of a set already read one metric of it.

All three shapes can be written today on the public API:
read the points through a handle or the iterators, then drive a new encoder.
`docs/advanced_usage.md` lists that loop under batch re-encoding.
A library function adds what the loop gets wrong easily:
the source's settings, the metric's identity, a start time that keeps the outputs in order,
and a path that copies a column without encoding it again.

No wire format change is needed.
Every output blob is a valid blob of the existing format.
One of them differs from what an encoder writes: a numeric column copy may keep a tag column that is all empty.

## Why the point count matters

A single-metric blob carries bytes that do not depend on its point count.
In the configuration measured below (numeric, v1 layout, Delta timestamps, no names, no compression)
they come to about 64:
a 32-byte header, a 16-byte index entry, a first timestamp as an 8-byte varint,
and a first value in full for Gorilla and Chimp or a column header for ALP.
That is 2.1 bytes per point at 30 points and 0.32 at 200.
A names payload adds to it, and an extended index entry (v2, over 65535 points) takes 32 bytes.

Measured on synthetic data (200 metrics, 96 blobs of 30 points, one point per second, Delta timestamps),
one metric taken out costs, in bytes per point:

| Points per blob | Blobs | ALP | Chimp, random walk |
|---|---|---|---|
| 30 (source boundaries) | 96 | 4.4–4.6 | 8.75 |
| 200 | 15 | 2.5–2.7 | 7.07 |
| 1000 | 3 | 2.5–2.6 | 6.82 |
| 2880 (one blob) | 1 | 2.4–2.7 | 6.77 |

The figures are from throwaway tests run on 2026-12-01 at commit 0e53413, which are not in the repository.
They are observations that a reader cannot check, they depend on the data,
and nothing in this design is accepted on them: the benchmarks of the phases below are the evidence.
On this data there is little left to gain past 200 points.

A single-metric blob also pays for its own timestamps.
In the measured shape, sharing timestamps among the 200 metrics saves the source 1.22 bytes per point;
a blob of one metric cannot share.

Text was not measured.

## API

```go
// The values of pointsPerBlob that are not a point count.
const (
    ExtractPerSourceBlob = 0  // one output blob per source blob that holds points of the metric
    ExtractSingleBlob    = -1 // every point in one output blob
)

// ExtractOption configures an extraction.
type ExtractOption = options.Option[*extractConfig]

// WithExtractEncoderOptions applies numeric encoder options on top of the settings taken from the source.
func WithExtractEncoderOptions(opts ...NumericEncoderOption) ExtractOption

// WithExtractTextEncoderOptions does the same for a text metric.
func WithExtractTextEncoderOptions(opts ...TextEncoderOption) ExtractOption

// WithExtractStartTime sets how the first timestamp of an output blob becomes the blob's start time.
// The default is time.UnixMicro.
func WithExtractStartTime(fn func(firstTimestamp int64) time.Time) ExtractOption

// Numeric.
func (b NumericBlob) ExtractMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)
func (b NumericBlob) ExtractMetricByName(metricName string, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)
func (bs BlobSet) ExtractNumericMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)
func (bs BlobSet) ExtractNumericMetricByName(metricName string, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)

// Text.
func (b TextBlob) ExtractMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)
func (b TextBlob) ExtractMetricByName(metricName string, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)
func (bs BlobSet) ExtractTextMetric(metricID uint64, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)
func (bs BlobSet) ExtractTextMetricByName(metricName string, pointsPerBlob int, opts ...ExtractOption) ([][]byte, error)
```

The numeric methods sit where the numeric handle is resolved today (`NumericBlob.Metric`, `BlobSet.NumericMetric`),
and the text methods beside the text readers of the same types.
The typed sets (`NumericBlobSet`, `TextBlobSet`) get none.
The ID and name forms follow the v1 pairs.

A `BlobSet` method reads the blobs of its own kind and ignores the others:
a name held as numeric and as text is extracted by each method from its own blobs.

The options and what both kinds share go in `blob/extract.go`,
the numeric methods in `blob/numeric_extract.go` and the text methods in `blob/text_extract.go`, each with a test file.
`errs.ErrMetricNotFound` and `errs.ErrInvalidExtractOption` are new.
The addition is new exported API, so it ships in a minor release (v1.16.0).

What these methods become in v2 is decided with v2 (owner, 2026-12-01) and is not part of this design.

### Examples

```go
// Lay 30-point blobs out again as 200-point blobs, with the settings the source has.
set, err := blob.DecodeBlobSet(stored...)
if err != nil {
    return err
}
out, err := set.ExtractNumericMetricByName("cpu.usage", 200)
if err != nil {
    return err
}
for _, b := range out {
    store.Put("cpu.usage", b)
}

// The output reads back as a set.
back, err := blob.DecodeBlobSet(out...)
h, ok := back.NumericMetricByName("cpu.usage")
```

```go
// One blob for the whole set, with another value encoding and compression.
out, err := set.ExtractNumericMetric(id, blob.ExtractSingleBlob,
    blob.WithExtractEncoderOptions(
        blob.WithValueEncoding(format.TypeALP),
        blob.WithValueCompression(format.CompressionZstd),
    ))

// The boundaries of the source blobs.
out, err := set.ExtractNumericMetric(id, blob.ExtractPerSourceBlob)

// Timestamps in milliseconds.
out, err := set.ExtractNumericMetric(id, 200, blob.WithExtractStartTime(time.UnixMilli))

// One metric of one blob.
out, err := numericBlob.ExtractMetric(id, blob.ExtractSingleBlob)

// A text metric, 500 points per blob, without compression.
out, err := set.ExtractTextMetricByName("job.state", 500,
    blob.WithExtractTextEncoderOptions(blob.WithTextDataCompression(format.CompressionNone)))
```

## Contract

The rules hold for both kinds unless one says otherwise.
"The source's sequence" is what the source reads for the metric before the call:
the numeric handle's points, or what `AllTexts` yields for a text metric.

1. **The points come back as they were.**
   Decode the output, build a set from it in any order, and read the metric:
   the sequence of timestamps, values and tags equals the source's sequence.
   Numeric values are compared as bits and text values as bytes.
   Nothing is sorted and nothing is removed, so repeated and out-of-order timestamps are kept where they are.
2. **Every output blob holds one metric** and is a complete blob on its own.
   It owns its bytes and aliases nothing of the source, which is not modified.
3. **`pointsPerBlob` divides the points.**
   - `N > 0`: every output blob holds exactly N points, the last one what remains.
   - `ExtractPerSourceBlob`: one output blob for each source blob that holds points of the metric, with those points.
   - `ExtractSingleBlob`: one output blob.
   - On a single blob the last two give the same result.
   - Any other negative value is an error.
   - A source blob that holds the metric with no points gives no output and is skipped in every mode.
4. **The output is in the order of the points.**
   The slice is ordered, and the start times of its blobs strictly increase (rule 5),
   so a set built from the blobs in any order reads them in the same order,
   and no two output blobs are the same bytes, which `DecodeBlobSet` would take for one.
5. **A blob's start time is its first point.**
   The header stores the start time as Unix microseconds, and a point's timestamp is in a unit the caller chose,
   so the first timestamp goes through a conversion: `time.UnixMicro` unless `WithExtractStartTime` gives another.
   The comparison that follows is made on the microsecond integer the header will hold,
   so two results that differ by less than a microsecond count as equal.
   When the result is not later than the start time of the output blob before it,
   which timestamps that repeat or go backwards cause, it becomes that start time plus one microsecond.
   Such a start time orders the blob and is not its first point.
   When no later start time can be stored, or the conversion's result does not fit the header,
   the call fails with `errs.ErrInvalidExtractOption`.
   The source blob's own start time is not used, in any mode.
6. **Settings come from the source, then from the caller.**
   The base is the earliest blob of the source that holds points of the metric.
   Numeric takes its timestamp encoding, value encoding, timestamp and value compression, byte order and layout version;
   text takes its timestamp encoding, data compression and byte order.
   The caller's encoder options are applied after it, in the order given across every option that carries them,
   and the last setting wins, with two exceptions: tags follow rule 7 and names follow rule 8.
   Sharing timestamps is not taken over; one metric has nothing to share with.
   Encoder options of the other kind fail the call with `errs.ErrInvalidExtractOption`;
   an option that carries none is accepted by both kinds and does nothing.
7. **Tags.**
   An output blob has tags when any source blob it was built from has them, whether or not the base does.
   A source blob without tags contributes one empty tag per point, as the set's readers do.
   A numeric output blob whose tags are all empty may be written without a tag column, as the encoder does today;
   a text output blob keeps its tags, as the text encoder does.
   The caller cannot turn tags off.
   The setting is judged after all options are applied:
   when it is off for an output blob built from a source blob with tags,
   the call fails with `errs.ErrInvalidExtractOption`, on both paths.
   Options that turn tags off and on again therefore pass.
   Turning tags on over a source without them is allowed.
8. **Identity.**
   The metric has one identity for the whole call.
   It is resolved over the whole source, before members without points are skipped and before the points are divided,
   and every output blob carries it.
   Three sets of blobs are kept apart:
   the source's blobs of the kind decide the identity,
   those with points of the metric decide the settings and give the points (rule 6),
   and those an output blob was built from decide its tags (rule 7).
   - The name: by name, the name given.
     By ID, the name the source's own resolution binds to the ID,
     which any blob that holds the metric with names supplies, with or without points;
     none when no such blob exists.
   - An output is started by name when there is a name, and by ID otherwise.
     An empty name, which only a blob another writer made holds, is a name:
     the encoder refuses to start a metric by it, and that error fails the call.
   - Neither the base blob nor the blobs with points decide this:
     a stripped blob must not drop a name that a blob before or after it supplies,
     or another name that collides on the ID would start to match the output.
   - A numeric output started by name carries a names payload
     when any blob of the source that holds the metric carries one, or when the caller passes `WithMetricNames`;
     every output blob of the call then carries it.
     Started by ID, `WithMetricNames` fails with `errs.ErrMetricNamesUnavailable` on both paths, as on the encoder.
   - A text output started by name carries a names payload, as the text encoder writes one by default,
     also when the source had none.
     `WithoutMetricNames` leaves it out; that is the caller's choice and the one way a known name is dropped.
   - An ID that two names of a set collide on resolves as the set's readers do: to the first of them in the set's order.
     A name resolves exactly, and skips members without names when it is not that first name.
     Within one blob an ID resolves to the first entry that has it, also when that entry has no points,
     which is then the error of rule 9 and not the next entry.
9. **Errors return no blobs.**
   - `errs.ErrMetricNotFound`: no blob of the method's kind holds the metric.
   - `errs.ErrInvalidNumOfDataPoints`:
     - `pointsPerBlob` is below `ExtractSingleBlob`;
     - the metric is held with no points at all;
     - the source holds more points of the metric than one call takes, `math.MaxInt/16`.
       A call decodes every point before it encodes any, and the columns' size in bytes must fit an `int`;
       only a 32-bit platform can reach this, with 2²⁷ points;
     - the largest output blob would hold more points than the encoder allows for the output's settings.
       Numeric: `MaxDataPoints`, which with the v1 layout is 6553,
       or 7281 for DeltaPacked timestamps with Raw values, or 8191 for Raw of both,
       and with the v2 layout is 2³²−1, or 2³¹−1 on a 32-bit platform.
       Text: 65535, whatever the settings.
       The count checked is the one an output blob would really hold, so a large N over few points passes.
       Nothing is split and the layout is not changed on the caller's behalf.
       Both paths run this one check before anything is written.
     - a column of the metric in a contributing blob does not decode to its point count,
       or a text metric's records do not end where its data ends: what `Verify` reports for that metric.
       Both paths check this, so a damaged source fails whatever the mode and options.
       Damage to another metric of the same blob does not fail the call,
       and an entry without points is skipped unchecked.
   - `errs.ErrInvalidExtractOption`: a nil option, a nil encoder option
     (a nil interface, a nil pointer in one, or a caller's type that embeds either), a nil start time function,
     encoder options of the other kind (rule 6), a start time that cannot be stored (rule 5),
     or tags turned off over a tagged source (rule 7).
     Nil options are found before any option is applied.
   - An error found after some output blobs were already built, in a later member or a later output, returns none of them.
   - Whatever the encoder returns for the caller's options, and for a blob too large to serialize.
     A copied blob is judged by its own size.
10. **It is safe to call concurrently** on one blob or set, as the readers are.

## How it works

### Reading the source's compression

A decoded blob does not record how its payloads were compressed;
`blobBase.flags` keeps the byte order, the tag and names bits and little else.
Rule 6 needs the compression types, two for a numeric blob and one for a text blob, so the decoders record them.
`blobBase` has one byte of padding, which holds them, and the struct stays 16 bytes.
A test pins that size, because every part of a numeric handle embeds the struct.

### Numeric: decode and encode

This path serves every mode.

1. Resolve a handle with the existing resolvers, which already cover collisions and members without names.
2. Build the output settings: an encoder configuration from the base blob, then the caller's options.
3. Check the point count of the largest output blob against the limit.
4. Decode the handle's timestamps, values and tags, each part to its count; a short column is an error.
5. For each output blob: take its points, work out its start time, and encode it with a new encoder.

### Numeric: copying a column

A column of the source is copied instead of encoded when both hold:

- the output blob is exactly one whole column of one source blob;
- the output's timestamp encoding, value encoding and byte order are that source blob's.

`ExtractPerSourceBlob` meets the first condition always.
A point count or `ExtractSingleBlob` meets it only where the boundaries happen to agree,
as with a `NumericBlob`, or a count equal to the source's.
Laying 30-point blobs out as 200-point blobs never does:
a column cannot be cut or joined as bytes alone, because each point is encoded against the ones before it
(see Not built).

The condition is a policy and is stricter than it must be:
several encodings do not depend on the blob's byte order.
The compression and the layout version may differ from the source's, as both lie outside the column.
The condition is tested per output blob, so a set of mixed encodings copies what it can.

The copy takes the metric's timestamp, value and tag ranges from the blob's decompressed payloads.
A metric that shares its timestamps already points at the group's range, which is copied like any other.

The columns are checked before they are copied:
each is decoded to the metric's point count, as `Verify` does for the metric.
The implementation decodes every member's columns once, whichever way its points are then written,
and a copied blob uses of that decode the first timestamp, for the start time.
The copy therefore saves the encode and the encoder's setup, not the decode.

The copy is never the reason a call fails: a blob it cannot write is encoded, and the encoder's result is the call's.
A column's range may hold bytes past its last point, which the copy carries and the encoder would not write,
and which can make a payload larger than a compression codec takes.

The reverse is allowed.
A source column may hold its points in fewer bytes than this encoder would write them in,
so a copy can succeed where encoding the same points would pass a size limit.
The copied blob is valid and holds the source's points, so the call succeeds;
the size limits apply to the blob that is written, not to the one the encoder would have written.

One encoder is made per call and the metric started on it, before any blob is written.
A name, an ID or an option that the encoder refuses then fails the call whichever way the blobs are written,
and a copied blob takes its header, byte order, codecs and metric ID from that encoder.

A writer for one metric puts the blob together:
header, names payload, one index entry at offset zero, and the three payloads compressed as the settings ask
(tags with Zstd, as always).
It uses the header, index entry, names and codec code the encoder uses,
and decides the index entry size as the encoder does:
extended in the v2 layout when the count exceeds 65535, compact otherwise.
The encoder's own `Finish` is not changed, which leaves its hot path as it is.

One thing differs from the decode and encode path, and the godoc says so:
the tag column stays when the source blob has tags, also when this metric's tags are all empty.
The bytes then differ from the other path's; what a reader gets is the same.

### Text: what differs

A text blob is not columnar, and four things follow for this design.

- **One data section of records.**
  A metric's points are one contiguous block of the decompressed data section, found by its index entry.
  A record is, with `lenT` and `tag` present only when the blob has tags:

  ```text
  Delta: zigzag-varint(ts - previous) | lenV | [lenT] | value | [tag]
  Raw:   0x08 | int64 in the blob's byte order | lenV | [lenT] | value | [tag]
  ```

  The Raw timestamp is a length-prefixed string of eight bytes, so it takes nine.
  Records are whole bytes and nothing but the timestamp depends on the record before.
- **The start time is part of the timestamps.**
  With Delta, `previous` is the timestamp of the record before, and for a metric's first record the blob's start time.
  Rule 5 therefore changes bytes:
  with the default conversion the first difference of an output blob is zero, unless rule 5 adjusted its start time.
  Another conversion, or an adjusted start time, makes that first difference larger or negative and never wrong:
  the encoder subtracts and the decoder adds in 64-bit arithmetic that wraps the same way.
- **Tags change the record.**
  The tag length byte is there when the blob has tags and absent otherwise,
  so records of a tagged and an untagged blob cannot be mixed as bytes.
- **One limit.**
  A metric holds at most 65535 points in a blob, and a value or tag at most 255 bytes.
  The second holds for anything read from a source.
  There are no layout versions and no shared timestamps.

### Text: decode and encode

As for numeric: resolve the metric in each text blob of the source with the set's resolver,
check each block as `Verify` does, check the limit, then write each output blob with a new text encoder,
adding the points one by one.

### Text: copying a block

A metric's block is copied when the output blob is exactly one whole block of one source blob,
and the output's timestamp encoding and tag setting are that source blob's.
With Raw timestamps the byte order must agree as well; a Delta block does not depend on it.

The block is walked once, record by record, which checks it and gives the first timestamp.
With Delta the first record's timestamp is written again as its difference from the output's start time,
and the rest of the block is copied; with Raw the whole block is copied.
Writing the first timestamp again can change its length, so the block written is not the source's size.

A writer for one metric puts the blob together as the text encoder does:

- header: `MetricCount` 1, `IndexOffset` 32 plus the length of the names payload, `DataOffset` 16 past that,
  and `DataSize` the length of the block as written, before compression;
- the names payload, when there is one;
- one index entry: the metric's ID, its count, the reserved field zero and `Offset` zero.
  The entry does not store a size; a decoder takes the last entry's from `DataSize`;
- the block, compressed as the settings ask.

## Cost

The figures of this section are observations from throwaway benchmarks that are not in the repository,
in one binary on one machine (2026-12-01, Ryzen 9 9950X3D), not layout-averaged.
They show where the time goes and are not acceptance evidence.

One encode of a single-metric numeric blob:

| Value encoding | 30 points | 200 points | Allocations |
|---|---|---|---|
| Chimp | 0.66 µs | 1.5 µs | 15 |
| ALP | 1.7 µs | 2.4 µs | 17 |

About 0.5 µs (Chimp) and 1.6 µs (ALP) of each does not depend on the point count:
making the encoder, finishing the blob and, for ALP, the search for the column's exponents.
At 30 points that is most of the time, which is where the copy applies.

Laying one metric of 96 blobs of 30 points out as 200-point blobs, per point:

| Value encoding | Decode | Encode | Cost per blob within the encode |
|---|---|---|---|
| Gorilla | 8.5 ns | 8.2 ns | not measured |
| Chimp | 10.1 ns | 8.3 ns | 2.7 ns |
| ALP | 7.7 ns | 13.5 ns | 8.2 ns |

A day of one metric at one point per second (86,400 points) is then under 2 ms.
Text was not measured.

The implementation's benchmark (`BenchmarkExtractNumericMetric`, 96 blobs of 30 points, one metric, per point),
with the same caveat of one binary on one machine:

| Value encoding | 200 points per blob | One blob | Per source blob, copied | Per source blob, encoded |
|---|---|---|---|---|
| Gorilla | 15.9 ns | 12.5 ns | 10.2 ns | 30.0 ns |
| Chimp | 16.9 ns | 14.0 ns | 12.0 ns | 32.1 ns |
| ALP | 18.8 ns | 8.9 ns | 7.8 ns | 61.8 ns |

The copy writes a source blob's points 2.7 to 7.9 times as fast as the encoder does, so it stays.
What is left of its time is the decode that checks the columns.

Text (`BenchmarkExtractTextMetric`, 96 blobs of 30 points, one metric of short values, per point, same caveat):

| Data compression | 200 points per blob | One blob | Per source blob, copied | Per source blob, encoded |
|---|---|---|---|---|
| Zstd (the default) | 67 ns | 57 ns | 120 ns | 142 ns |
| S2 | not measured | not measured | 30 ns | 53 ns |
| None | 33 ns | not measured | 24 ns | 40 ns |

With Zstd, compressing each output blob is three quarters of the time per source blob, copied or encoded,
so the copy gains a sixth there and 1.7 times without it.
What else the copy spends is the decode of every point into strings, which a copied blob does not use.

## Phases

1. **Numeric, decode and encode.**
   The options, the compression record in `blobBase`, the numeric methods with the decode and encode path for every mode,
   tests, godoc, a section in `docs/advanced_usage.md` and the changelog.
   A benchmark of the three modes over a set of 30-point blobs.
2. **Numeric, copying a column.**
   The single-metric writer, the condition, tests, and the same benchmark with the copy.
   The copy stays only if the benchmark shows it clearly ahead on 30-point blobs.
3. **Text.**
   The text methods with both paths, tests and documentation.

Each phase gets an external review before it is reported done, and `make test` and `make lint` pass.

## Not built

- **Joining or cutting numeric columns without encoding them.**
  It is possible for most encodings:
  Raw columns and tags join as bytes;
  a Delta timestamp column joins after its first two entries are written again;
  a Gorilla or Chimp column joins after its first value is written as an XOR and the rest is shifted by up to seven bits,
  because neither encoder writes a code that depends on earlier state before it has set that state itself.
  DeltaPacked joins only where the column before ends on a full group of four,
  and an ALP column has its own exponents, base and width, so it is packed again.
  What a join needs from the column before it, the last timestamp, difference and value and the bit it ends on,
  takes a decode of that column, as does a cut.
  So only the encoding of the points is saved, about 5 to 6 ns of the 16 to 21 ns per point measured above,
  for a separate piece of bit-level code per encoding.
- **Joining or cutting text blocks without encoding them.**
  Records are whole bytes, so a walk finds any boundary and one timestamp per joint is written again.
  The third phase's benchmark does not ask for it: with the default compression the encoder is a small part of the time.
- **Checking a text block without decoding it where it is copied.**
  Every member's points are decoded into strings before a blob is written, which a copied blob does not need:
  the walk that checks its records and its first timestamp are enough.
  It would bring the text copy closer to the numeric one where the data is not compressed with Zstd.
- **Reusing one encoder across output blobs.**
  The encoders have no reset.
  A profile of the first phase's benchmark, per source blob over Chimp and ALP,
  puts making the encoder at a tenth of the time.
  What an ALP blob costs whatever its point count is the search for its exponents, which is part of encoding a column
  and which a reused encoder would run all the same; the column copy is what avoids it.
- **Every metric of a set in one call.**
  The caller loops over `MetricNames` or `MetricIDs`.
- **Dropping an all-empty tag column on the numeric copy path.**
- **Sorting or removing repeated timestamps.**
  The points are the source's (rule 1).
- **Accessors for a blob's compression types.**
  The record is internal until someone asks to read it.

## Tests

Shared, in `blob/extract_test.go`:

- start times: the first point's, strictly increasing, with timestamps that repeat and go backwards,
  with N below a source blob's count, and through `WithExtractStartTime(time.UnixMilli)`;
  at the ends of the range: repeated `math.MaxInt64`, an adjustment that reaches the maximum,
  `math.MinInt64`, a conversion finer than a microsecond, and one out of range;
  identical chunks repeated, read back from shuffled output through `DecodeBlobSet`;
- options: nil options, nil encoder options and a nil start time function;
  the same encoder options in one option and spread over several give the same output, the last setting winning;
  tags turned off then on pass, and on then off fail over a tagged source;
  encoder options of the other kind fail, and an option that carries none does nothing for either kind;
- an error that arises after a first output blob was built
  (damage in a later member, tags turned off over a later tagged member, a start time that runs out)
  returns no blobs;
- shuffled output reads back the same through `DecodeBlobSet`,
  and through blobs decoded one by one and given to `NewBlobSet`;
- `blobBase` is 16 bytes, and the compression record reads back for every combination.

Numeric, in `blob/numeric_extract_test.go`:

- for each mode, the output decodes, passes `Verify`, and its handle reads the source handle's sequence (rule 1),
  from the output slice as returned and reversed;
- every pairing of the three timestamp encodings with the five value encodings, in both byte orders,
  the v1 layout and both index forms of the v2 layout;
- values compared as bits: both zeros, infinities, subnormals and several NaN payloads;
  ALP columns forced into each of its layouts, with exceptions;
- point counts: every blob but the last holds N; N of 1, N equal to and above the total;
  per-source output has one blob for each member that holds points of the metric and none for the others;
- settings: taken from the earliest member that holds points in a set of mixed encodings, compression,
  byte order and layout; each one overridden by a caller option;
  each compression type for timestamps and for values, also where a copied member's differs from the output's;
- sources with shared timestamps (a member that owns the timestamps, one that borrows them,
  and a metric with its own in the same blob); the output shares nothing;
- tags: on every member, on some members only with the base without them, all empty,
  a metric with empty tags beside one with tags, an output that spans tagged and untagged members,
  and `WithTagsEnabled(false)` over each;
- identity: by ID and by name over sources with names, without names and stripped,
  a set where two names collide on one ID, and a name held as text only;
  a stripped member ahead of a named one ahead of a colliding name, through both selectors and every mode,
  with a lookup of the other name on each output blob alone and on the set built from them;
  a named member without points ahead of a stripped member with points ahead of a colliding name:
  the output carries the first name, and `WithMetricNames` succeeds;
  stripped blobs followed by named ones, divided so that an output blob holds stripped points only: it carries the name;
  `WithMetricNames` with and without a known name;
- members that hold the metric with no points: before, between and after members with points,
  with other settings and names than the base, alone, and against a metric that is absent;
- limits: each v1 limit and one past it, an encoding option that changes the limit,
  a large N over few points, 65535 and 65536 points in the v2 layout;
- errors: metric not found, an invalid `pointsPerBlob`,
  a truncated timestamp, value or tag column in the first and in a later member;
  none returns a blob, and a damaged metric beside the extracted one does not fail the call;
- the source's bytes are unchanged, and writing to one output changes neither the source nor the other outputs,
  also for an uncompressed source, where the codec returns its input, and for a source decoded with borrowed names;
- concurrent extractions with different options.

For the numeric copy:

- from sources the current encoder wrote, the copy's output equals the decode and encode path's byte for byte,
  for every encoding pair, both layouts and both byte orders, except where all of the metric's tags are empty;
- the copy is taken when its condition holds and not otherwise, which a test hook on the path counts;
- a caller option that changes an encoding or the byte order takes the other path,
  and one that changes the compression does not;
- the written blob has one index entry at offset zero, the right magic and offsets, and tags compressed with Zstd;
  a compact entry is kept when a column is longer than 65535 bytes, since only the count needs the extended form;
- a truncated column fails the copy with the error the other path gives.

Text, in `blob/text_extract_test.go`:

- for each mode, Delta and Raw timestamps, both byte orders, every data compression:
  the output decodes, passes `Verify`, and reads the source's sequence, from the slice as returned and reversed;
- values and tags that are empty, 255 bytes long, and not valid UTF-8;
- the first timestamp of every output blob with the default conversion, with `time.UnixMilli`,
  with an adjusted start time (a first difference that is not zero),
  and with a start time far enough from the timestamp for the difference to wrap,
  between later points as well;
  each read through iteration, `TimestampAt`, `TextAt`, `Materialize` and `MaterializeTextMetric`;
- Raw records: the `0x08` prefix, both byte orders;
- tags: as for numeric, and an all-empty tagged output keeps its tags;
- identity: as for numeric; an output by name over a source without names carries the name,
  and `WithoutMetricNames` leaves it out;
- limits: 65535 points in one output blob and one past it, in each mode;
- a name held as numeric and as text: each method extracts its own kind;
- errors: as for numeric, with a block whose records end early and one whose records leave bytes over;
  an entry without points is skipped, with or without bytes left in it;
- for the copy: equal bytes to the decode and encode path from sources the current encoder wrote,
  taken when its condition holds and not otherwise;
  an untagged block with tags turned on by option takes the other path,
  and tags turned off over a tagged block is the error of rule 7;
  a first timestamp that grows and one that shrinks when written again, with the header's data size following it;
  a named Delta block copies between byte orders with its records unchanged and its header, names and index rewritten.

Two fuzz targets, numeric and text, feed decoded fuzz blobs through every mode and check rule 1 or an error, never a panic.

## Review

The Codex review of the first draft (`tmp/single-metric-extract_v1_review.md`, not committed)
found the column copy sound and the contract around it not ready.
Rules 5 to 9 changed for it:
tags can no longer be turned off by an option, and follow every contributing blob and not the base;
start times are compared as the header stores them, and one that cannot be stored is an error;
a known name survives a stripped base;
members without points are skipped;
the point limit is the encoder's for the output's settings.
It also showed that the copy and the other path disagreed on a damaged column.
The owner chose to check the column on both paths, and to leave the v2 form of the API to v2.

The first draft covered numeric metrics alone.
The owner asked for text in the same document, so that one review reads the contract against both kinds.

The second Codex review (`tmp/single-metric-extract_v2_review.md`, not committed) found no error in the text mechanisms:
the first Delta timestamp is the only one that depends on the blob, and every reader decodes it the same way.
It found the identity rule still tied to the blobs with points,
so that a name supplied by a member without points, or by a later member than an output blob's own, was lost;
rule 8 now resolves one identity over the whole source.
It also asked for the Raw text record's length byte and the text writer's header fields to be written out,
for the order in which options compose, and for three sentences that claimed more than the design does.

The third Codex review (`tmp/single-metric-extract_v3_review.md`, not committed) found each of those resolved,
nothing new, and the design ready to implement.

The first phase had three Codex reviews of the code (`tmp/single-metric-extract_phase1_post_implementation_review_v*.md`).
The first found three defects at the edges of the input:
a sum of point counts that overflowed on a 32-bit platform,
an empty metric name taken for no name, which dropped the name from the output,
and a start time within the last microsecond the header stores, which was refused.
It also asked for the full encoding matrix, a shared timestamp group of another length than its metric,
and a name that is absent while another name holds its hash.
The second found that a sum which fits an `int` could still be too large to allocate columns for,
which the limit on the points of one call answers (rule 9).
The third found nothing.

The second phase had four Codex reviews of the code (`tmp/single-metric-extract_phase2_post_implementation_review_v*.md`).
They found the writer's layout, its ownership of the output and its use under concurrency sound from the first.
The first found that a copy could fail where encoding succeeds, on a column with bytes past its last point,
which the fallback to the encoder answers.
It also asked for the byte comparison against the encoder to cover every encoding, layout, byte order and compression.
The second found the reverse, a copy that succeeds where the encoder's larger blob would be refused.
That is left as it is and stated under "Numeric: copying a column"; the third review agreed.
The third found a size sum that could overflow on a 32-bit platform, now added in 64 bits.
The fourth found nothing.

The owner confirmed on 2026-12-01 that a copy which succeeds where the encoder's larger blob would be refused stands.

The third phase had one Codex review of the code (`tmp/single-metric-extract_phase3_post_implementation_review_v1.md`).
It found the text writer, the timestamp written again in a copied block, the tag rule and the shared source resolution sound,
and nothing that blocks merging.
It asked for the probe encoder's second buffer to be returned to its pool,
and named tests that were missing, which were added:
a copied blob with an adjusted start time, a first timestamp longer than it needs to be,
a blob of 65535 points copied whole, an empty name, two names of one blob on one ID, and concurrent calls.

Before the pull request the whole branch had two reviews by readers who had not seen it,
Codex and Gemini 4 Carbon (`tmp/single-metric-extract_branch_review_codex.md`, `..._gemini.md`, not committed).
Codex found that a nil pointer to a caller's type that embeds an option passed the nil check and panicked;
the check now applies each option to a scratch value and takes a nil dereference for a nil option,
so the language decides which embedded option a caller's type stands for.
That also finds a nil option embedded in a type passed by value.
It also found the documentation silent on the limit of one call and on the 32-bit limit of a blob,
and promising a copy where the code tries one and encodes when it cannot.
Gemini reported that an output could be written under another ID than the metric's,
from a blob whose name does not hash to its entry's ID.
No decoder accepts such a blob, which a test now pins, so the code is unchanged.
From its smaller points: options are now judged before the point limit for text as for numeric,
the fuzz targets also extract by name and from a set of two blobs, and three godoc notes were added.

