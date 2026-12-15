# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.16.3] - 2026-12-15

Dependency upgrades, with no change to the API or the encoded format.

### Dependencies

- **`github.com/pierrec/lz4/v4` v4.1.27 → v4.1.35.**
  Upstream retracted v4.1.23 through v4.1.29,
  because `Reader.WriteTo` drops data after a partial `Read` (pierrec/lz4#251).
  Mebo uses only the block API, `CompressBlock` and `UncompressBlock`, so it was not affected,
  but it no longer depends on a retracted version.
- **`github.com/klauspost/compress` v1.19.0 → v1.21.0.**
  It brings upstream fixes to the Zstd decoder.
  Zstd and S2 output may differ in its bytes from earlier versions;
  payloads written by earlier versions decode as before.
  v1.21.0 deprecates S2 in favour of `github.com/minio/minlz`, a different format.
  S2 is one of mebo's compression types, so mebo keeps it.
- **`github.com/stretchr/testify` v1.11.1 → v1.12.1**, used by tests only.
- `golang.org/x/sys` stays at v0.47.0: v0.48.0 and later require Go 1.26,
  and mebo still supports Go 1.25.

## [1.16.2] - 2026-12-15

Faster Chimp materialization on a CPU with AVX2,
and faster Chimp writes on a CPU with BMI2,
with no change to the API or the encoded bytes.

### Performance

- **Materializing one Chimp metric across the blobs of a set now has a kernel on a CPU with AVX2 and no AVX-512.**
  `BlobSet.MaterializeNumericMetric`, `NumericBlobSet.MaterializeMetric` and their `ByName` forms decode its columns in groups,
  which have had an AVX-512 kernel alone since v1.14.2.
  The new kernel needs AVX2 only, and takes a group of columns under the rules v1.14.2 lists.
  Over 1,000 blobs of 30 to 40 points, with a mix of gauges, counters, near-constant and full-precision columns,
  one metric goes from 263.9 to 171.6 µs (7.5 to 4.9 ns per point), 35% faster.
  Gauges alone are 44% faster, full-precision values 40%, counters 24%;
  blobs that all hold 35 points 41%, 150 points 45% and 10 points 26%;
  sets of 4, 8 and 64 blobs 14%, 32% and 35%, and a set with tags 19%
  (little endian, V2 layout, shared DeltaPacked timestamps, no stored names, data that is not repeated between iterations;
  layout-averaged, Ryzen 9 9950X3D).
  That CPU has AVX-512: both sides ran with one AVX-512 feature masked (`GODEBUG=cpu.avx512dq=off`),
  which leaves the earlier code without a kernel and makes the new code take the AVX2 kernel.
  Nothing was measured on a CPU that has AVX2 only,
  and nothing on Intel's Gracemont efficiency cores, which the kernel is written for.
  For Gracemont there is a static check alone:
  every instruction form of the kernel was looked up on uops.info under Alder Lake-E, none runs from microcode,
  and the kernel uses no gather and no variable blend.
  The API and the encoded bytes are unchanged, and the result is identical to the scalar decode's.
- **A metric whose columns never enter the kernel is about 2% slower on a CPU with AVX2 and no AVX-512.**
  The group path now asks whether a group would enter the kernel before it declines,
  a cost a CPU with AVX-512 has carried since v1.14.2.
  Near-constant values go from 129.3 to 132.6 µs and constant values from 96.7 to 98.8 µs
  (1.9% to 2.5% slower; 1.9% and 1.3% on one binary with the group decode switched on and off).
  A set whose Chimp columns are spread thinly among another encoding (one blob in eight, in the benchmark)
  measured 2.6% and 2.8% slower in two runs (521.2 to 535.0 µs in the first), and up to 5.5% in one code layout.
  Sets of one to three blobs, ALP-RLE values and a process without a kernel are unchanged, within 0.5%.
- **A CPU with AVX2 and AVX-512 now runs the AVX2 kernel.**
  On the Ryzen 9 9950X3D it is about 5% faster than the AVX-512 kernel on the mix above (179.7 to 170.1 µs),
  and 14% faster where columns are long or change in every bit
  (blobs of 150 points 670.8 to 577.2 µs, full-precision values 218.7 to 187.8 µs);
  short or quiet columns are within 3%.
  The two kernels were compared in runs of their own with no feature masked,
  so their AVX2 times differ from those above;
  the 14% figures come from a noisier run, ±4% to ±12% on those rows.
  The order was decided on that one CPU, a Zen 5, where gathers are comparatively slow.
  The AVX-512 kernel stays in the library.
- **`GODEBUG=cpu.avx512dq=off` no longer turns the group decode off on a CPU with AVX2.**
  It is the switch v1.14.2 documented, and it now leaves the AVX2 kernel running.
  `GODEBUG=cpu.avx2=off` selects the AVX-512 kernel on a CPU with AVX-512 DQ and BW,
  and turns the group decode off on a CPU without them.
  `GODEBUG=cpu.avx2=off,cpu.avx512dq=off` turns it off for the whole process.
  `cpu.avx2=off` is a setting of the Go runtime, not of the group decode:
  it reaches everything in the process that asks for AVX2.
  In mebo that is also the packing kernel of the DeltaPacked timestamp encoder, on every CPU,
  the DeltaPacked timestamp decode kernel on a CPU without AVX-512 VBMI,
  and the delta-of-delta kernel of the Delta and DeltaPacked timestamp encoders on a CPU without AVX-512.
  `cpu.avx512dq=off` turns off the ALP kernels, as before.
- **Writing Chimp values is faster, point by point (8% to 26% for whole blobs) and in slices.**
  A scalar kernel encodes Chimp values in runs, with BMI1 and BMI2 instructions and no vector register.
  `AddDataPoints` hands it a metric's values at once.
  For `AddDataPoint` the Chimp encoder keeps up to 64 values in a buffer of its own and hands them to the kernel together,
  and `AddDataPoint` now calls the Chimp encoder by its type, so that the compiler inlines the store.
  A whole blob written the way a metrics consumer writes it,
  each metric started by its name and given its points one `AddDataPoint` at a time,
  takes from 88.61 to 81.68 µs for 256 metrics of 10 points (7.8% faster),
  from 59.59 to 49.21 µs for 100 metrics of 30 points (17.4%),
  and from 3.018 to 2.232 ms for 2,000 metrics of 100 points (26.1%).
  256 metrics of 10 points are 8.0% faster with tags, 9.1% started by hashed IDs and 10.2% by ascending IDs
  (V2 layout, shared DeltaPacked timestamps, no timestamp or value compression, tags compressed with Zstd;
  per 100 metrics 35 gauges, 20 counters, 18 near-constant and 27 full-precision columns,
  and a different blob on every operation).
  100 metrics of 50 points,
  in four value patterns (integers, two decimals, full precision, two decimals with an occasional outlier),
  are 9.9% to 15.7% faster point by point and 19.3% to 28.5% faster through `AddDataPoints`;
  with 513 points, two decimals and full precision are 20.4% and 20.0% faster point by point,
  and 33.6% and 37.1% through `AddDataPoints`
  (DeltaPacked timestamps, the encoder's other defaults).
  All figures are layout-averaged (four code layouts, three rounds each) on a Ryzen 9 9950X3D, a Zen 5.
  Gorilla, ALP and Raw values are unchanged, within 1.3% (point by point, 50 mixed values per metric).
  The API and the encoded bytes are unchanged:
  tests compare the encoder's state with the previous loop's after every call that leaves no value waiting,
  and compare whole blobs encoded with the kernel and without it.
  The number of allocations is unchanged;
  each encoder holds the buffer of 64 values,
  about 570 bytes more per blob:
  0.1% to 1.5% more bytes allocated in these rows, and 1% fewer for 2,000 metrics of 100 points.
  Nothing was measured on an Intel CPU,
  and nothing on Intel's Gracemont efficiency cores, which the kernel is written for.
  For Gracemont there is a count alone:
  one value takes 54 instructions in the kernel against 81 in the previous loop,
  and every instruction on that path that was looked up is one micro-operation there.
  A core that issues fewer micro-operations a cycle than the Zen 5 has less room to overlap them,
  so the gain there is likely smaller.
- **Very short Chimp columns cost a little more.**
  In the codec, 100 columns of one value written with `WriteSlice` go from 341.9 to 659.7 ns,
  about 3 ns more per column (93% slower);
  two values take 24% more and three values 12% more;
  written with `Write`, one, two and three values take 61%, 28% and 14% more.
  These are merged medians over the four code layouts.
  Columns of four values written with `WriteSlice` are 4.6% faster merged,
  and from 10 values on both methods are 15% to 71% faster merged,
  except a sparse column of 10 values written with `WriteSlice`, which is unchanged merged.
  One code layout of the four is much slower on three `WriteSlice` rows:
  three values about 64% slower, four values about 34% and sparse columns of 10 values about 24%.
  The cost is not the kernel's:
  with the kernel switched off, 100 columns of one value written with `WriteSlice` still go from 343.0 to 553.9 ns.
  In whole blobs, 256 metrics of one, two and three points are 0.9%, 0.6% and 0.7% slower.
- **`GODEBUG=cpu.bmi2=off` (or `cpu.bmi1=off`) turns the Chimp encode kernel off.**
  The kernel runs on a CPU that reports BMI1 and BMI2, which every CPU with AVX2 does;
  without them, or with the switch, Chimp values go through the previous loop.
  `cpu.bmi2=off` is a setting of the Go runtime, not of the kernel:
  nothing else in mebo reads it,
  but Go's own `math/big`, SHA-1, SHA-256, SHA-512 and ChaCha20-Poly1305 can choose slower code under it
  (SHA-1 and SHA-256 do not change where the CPU has SHA-NI, as of Go 1.26.7).
  With the kernel off, the whole-blob rows above are within 1.3% of before.
  Point by point, 50 full-precision and 50 mixed values per metric are 3.4% and 4.2% slower,
  and 513 full-precision values 3.1%;
  `AddDataPoints` of integers is 2.6% slower.
  In the codec, `Write` is 2.0% to 17.5% slower on columns of 10 values or more,
  and 8% to 54% slower on columns of one to four values.

## [1.16.1] - 2026-12-12

Faster point walks over shared timestamps,
and a faster encoder for metrics written by name,
with no change to the API or the encoded bytes.

### Performance

- **`All` and `AllByName` read the timestamps a blob has already decoded.**
  On a blob without tags, a metric whose timestamps are a shared group
  now pairs its value column with the timestamps decoded when the blob was opened,
  as `ForEach` has done since v1.14.1, instead of decoding its timestamp column again.
  `AllByName` is 14% to 27% faster with Gorilla and Chimp values, 25% to 34% with ALP,
  34% with ALP-RLE and 36% with Raw values,
  and `BlobSet.AllNumericsByName` 12% to 18% with Chimp values
  (10 to 150 points, shared timestamps, no tags, a different metric on every call;
  layout-averaged, Ryzen 9 9950X3D).
  The ALP and ALP-RLE iterator allocates 4 times instead of 5,
  and still decodes the values once, when it is built, as before.
  A Gorilla or Chimp iterator takes 112 bytes instead of 96, with the same 3 allocations.
  ALP and ALP-RLE columns of more than 8192 points, blobs with tags and metrics outside a shared group take the previous path.
  On a blob whose timestamp bytes were cut in memory after it was opened,
  `All` now yields the whole metric from the timestamps decoded at open, as `ForEach` already did.
- **Point walks over shared timestamps call the callback from the decode loop.**
  This is the path v1.14.1 added to `ForEach` and `ForEachByName` on a `NumericBlob` and a `NumericBlobSet`,
  and to `NumericMetric.ForEach` and `ForEachRange`.
  Gorilla and Chimp values are decoded point by point in loops that call the callback themselves,
  so a walk stopped early still decodes nothing past its stop.
  ALP and ALP-RLE columns are decoded whole into a pooled buffer and paired with the timestamps.
  Raw values in the host's byte order are read in place.
  With Gorilla and Chimp values a walk is 2.5% to 12% faster,
  with Raw values 17% to 19%,
  and with ALP values 7% to 26% under a callback that only reads the point.
  Under a callback that keeps running totals an ALP walk ranges from 5% faster to 3.6% slower;
  the 3.6% is `NumericMetric.ForEach` over 150 points, where the added cycles land in the callback.
  Walks over blobs with tags and over metrics outside a shared group take the previous path;
  for 30-point Chimp metrics they measured 1.9% faster to 0.5% slower and 2.7% faster to 2.4% slower.
  In single code layouts, a walk over metrics outside a shared group measured up to 8.7% slower,
  and a Gorilla walk stopped at its first point up to 6.9% slower;
  with five copies of each benchmark binary, every layout was within 5%.
- **Writing a blob by metric name is 6% to 19% faster.**
  At `Finish` the numeric encoder now orders its index entries by sorting (metric ID, position) keys once,
  which keeps two entries of one ID in the order they were added.
  The name tracker of both encoders no longer keeps a set of every name:
  until two names share a hash, the map from hash to name tells whether a name was seen,
  and the set is built only once that happens.
  A numeric blob of 256 metrics × 10 points written by name goes from 110.6 to 89.3 µs (19% faster),
  with tags 17%, 100 × 30 points 9%, 2000 × 100 points 6%,
  and the same 256 × 10 written by hashed IDs 6%
  (V2 layout, shared DeltaPacked timestamps, Chimp values, uncompressed;
  layout-averaged, Ryzen 9 9950X3D).
  A text blob written by name is 14% faster.
  Metrics added in ascending ID order are unchanged.
  The output, errors included, is the same as before in all 3,960 encoder configurations checked,
  2,888 of which finish a blob.

## [1.16.0] - 2026-12-03

A way to write one metric of a blob or a blob set as blobs that hold that metric alone,
with no change to the encoded bytes or to any existing API.

### Added

- **`BlobSet.ExtractNumericMetric` writes one numeric metric of a set as blobs that hold that metric alone.**
  It serves laying stored data out again, such as blobs of 30 points into blobs of 200.
  The caller gives the point count of an output blob,
  or asks for the source's own boundaries (`ExtractPerSourceBlob`) or for one blob (`ExtractSingleBlob`).
  `ExtractNumericMetricByName` takes a name,
  and `NumericBlob.ExtractMetric` and `ExtractMetricByName` do the same for one metric of one blob.
  - The output is encoded blobs, which `DecodeBlobSet` reads back in any order,
    with the timestamps, values and tags the set had for the metric, nothing sorted or removed.
  - Each output blob takes its settings from the earliest blob with points of the metric:
    encodings, compression, byte order and layout.
    `WithExtractEncoderOptions` changes them.
    Tags cannot be turned off over data that has them, and a metric name the set knows is kept.
  - Each output blob takes the first timestamp of its points as its start time, read as Unix microseconds;
    `WithExtractStartTime` gives the conversion for another unit.
    The start times strictly increase:
    a blob whose first timestamp is not later than the blob before it starts one microsecond after that blob.
  - The metric's columns are checked as `Verify` checks them, so a damaged source returns an error and no blobs.
  - An output blob that is exactly one source blob's points, in that blob's encodings and byte order,
    is written from the source's columns without encoding a point.
    `ExtractPerSourceBlob` gives every output blob such boundaries.
    Such a blob keeps the tag column of a source blob that has tags, also when the metric's own tags are all empty.
  - `errs.ErrMetricNotFound` and `errs.ErrInvalidExtractOption` are new.
- **`BlobSet.ExtractTextMetric` does the same for a text metric,**
  with `ExtractTextMetricByName`, `TextBlob.ExtractMetric` and `ExtractMetricByName`,
  and `WithExtractTextEncoderOptions` for the text encoder's options.
  - A text blob holds at most 65535 points of one metric, so one output blob does too.
  - An output blob has tags when a source blob it was built from has them, and keeps them when they are all empty.
  - An output blob started by name carries the name unless the caller passes `WithoutMetricNames`.
  - A blob's first delta timestamp is the difference from its start time,
    so a blob copied from the source's records has that one timestamp written again.

## [1.15.0] - 2026-11-29

A way to tell which metrics of one blob read the same timestamps,
with no change to the encoded bytes or to any existing API.

### Added

- **`NumericMetric.TimestampGroup()` tells a reader that two metrics of one blob read the same timestamps.**
  It returns a `TimestampGroupID`, a comparable value that can key a map,
  for a handle whose points are in one blob and whose timestamps the blob stores once for several metrics
  (`WithSharedTimestamps`).
  Two handles with equal IDs have the same timestamps on every timestamp accessor,
  so a result that depends on the timestamps alone, such as the largest gap in a window,
  can be computed once per group instead of once per metric.
  The promise does not reach `ForEach` and `At`, which also read the metric's values and tags.
  Unequal IDs say nothing: the same bytes decoded twice give different IDs.
  It reports no ID for a metric with timestamps of its own and for a handle with points in several blobs.
  The call reads no timestamp and allocates nothing.
  An ID keeps its group's decoded timestamps in memory while it is held.

## [1.14.2] - 2026-11-14

Faster materializing of one Chimp metric across the blobs of a set on a CPU with AVX-512,
and a faster lookup of one Chimp value by index, with no change to the API or the encoded bytes.

### Performance

- **Materializing one metric across the blobs of a set is 22% to 38% faster with Chimp values, on a CPU with AVX-512.**
  `MaterializeNumericMetric` and `MaterializeNumericMetricByName` on a `BlobSet`,
  and `MaterializeMetric` and `MaterializeMetricByName` on a `NumericBlobSet`,
  now decode the metric's Chimp columns of up to eight blobs together,
  one value of each column per step, in an AVX-512 kernel.
  Over 1,000 blobs of 30 to 40 points, with a mix of gauges, counters, near-constant and full-precision columns,
  one metric goes from 259 to 180 µs (7.4 to 5.2 ns per point), 30% faster.
  Gauges alone are 38% faster, full-precision values 29%, counters 22%;
  blobs of 150 points 36%, sets of 4 to 64 blobs 11% to 31%, and a set with tags 12%
  (little endian, V2 layout, shared DeltaPacked timestamps, no stored names, data that is not repeated between iterations;
  layout-averaged, Ryzen 9 9950X3D).
  The data is synthetic, and the rules for when a group of columns uses the kernel were set from it.
  A group stays on the code it ran before when fewer than four of its Chimp columns can enter the kernel
  (a column that is the last of its payload cannot),
  or when its columns average under 12 encoded bits per value, as columns that rarely change do.
  After a group that stays out, the metric's columns in the next 56 blobs that hold it are decoded as before too,
  and the group behind them is asked again,
  so a metric that is quiet for a while gets the kernel back once its values change again.
  Sets where no group enters the kernel are slower than before this change.
  Sets of other encodings, sets of one to three blobs and a constant metric measured up to 1% slower,
  which is close to what the measurement resolves.
  A metric that stays quiet for the whole call measured 2.9% and 1.5% slower in two runs.
  A set whose Chimp columns are spread so thinly among another encoding that no eight blobs in a row hold four of them
  (one blob in eight, in the benchmark) measured 3.5% and 5.3% slower in two runs, and up to 7.5% in one code layout,
  for 1.6% more instructions.
  The kernel needs AVX-512 F, BW and DQ.
  `GODEBUG=cpu.avx512dq=off` turns it off for a process, together with the ALP kernels.
  A CPU without those instructions, and every arm64 build, runs the code it ran before.
  The result is the same in every element as before, for damaged blobs too.

- **Looking up one Chimp value by index is about twice as fast.**
  `ValueAt` on a Chimp column that has not been materialized replays the column up to the index.
  It now reads the column the way a full decode does, and passes a run of unchanged values in one step.
  Reading the last point of a 30-point column goes from 254 to 131 ns, and of a 150-point column from 1,219 to 624 ns
  (codec level, a mix of gauges, counters and near-constant columns that is not repeated between iterations;
  layout-averaged, Ryzen 9 9950X3D).
  The lookup is still linear in the index.
  On a 32-bit build a Chimp column of 256 MiB or more is no longer readable through `ValueAt`.

## [1.14.1] - 2026-11-12

Faster decoding of numeric blobs, faster point walks on blobs that share timestamps,
and a faster decode of constant ALP columns, with no change to the API or the encoded bytes.

### Performance

- **Decoding a numeric blob is 31% to 66% faster.**
  `DecodeBlobSet` over 2880 blobs of 200 metrics and 30 points
  (little endian, V2 layout, shared DeltaPacked timestamps, no stored names; layout-averaged, Ryzen 9 9950X3D)
  goes from 20.4 to 8.0 ms with Chimp values, from 27.1 to 14.2 ms with ALP-RLE and from 35.3 to 23.2 ms with tags,
  and its allocations fall from 31,696 to 23,056.
  Two changes do it.
  The decoder found the timestamp offsets that several metrics share with two maps per blob;
  it now sorts the offsets in an array on the stack.
  And a compact little-endian index entry is read in place,
  where a parser was called through a func value for every entry and returned the entry by value.
  The second change reaches every numeric blob with compact little-endian entries:
  the same set without shared timestamps decodes in 5.3 ms instead of 11.3.
- **Point walks read the timestamps a blob has already decoded.**
  `ForEach` and `ForEachByName` on a `NumericBlob` and a `NumericBlobSet`, and `NumericMetric.ForEach` and `ForEachRange`,
  decoded a metric's timestamps on every call, also when the blob had decoded them at open as a shared group
  or `Materialize` had decoded them on the handle.
  On a blob without tags they now walk the value column alone and pair it with those timestamps:
  19% to 22% less time per point on 30-point blobs with Chimp or ALP-RLE values (12.0 to 9.5 ns per point with Chimp),
  and a walk stopped at its first point is 40% to 68% faster, since it no longer decodes the column's timestamps first.
  ALP and ALP-RLE columns of more than 8192 points, blobs with tags and metrics outside a shared group take the previous path,
  where a walk stopped at its first point pays about 2 ns for the check.
  `All`, `AllByName`, `ForEachValues` and `ForEachTimestamps` are unchanged.
- **A constant ALP or ALP-RLE column decodes by a fill.**
  A column whose codes are zero bits wide went through the scalar loop, which read zero bits per value.
  The bulk decode now computes the value once and fills the column: 268 to 27.6 ns at 150 points and 62.7 to 15.5 ns at 30,
  for flat materialization, `ForEach`, and `ForEachValues` up to 8192 points.
  `ValueAt` and the streaming readers are unchanged.

## [1.14.0] - 2026-11-11

### Added

- **`NumericMetric.SearchTimestamp(ts)`** returns the first index whose timestamp is not below `ts`
  and whether that timestamp equals `ts`, as `slices.BinarySearch` does, and `Len()` when there is none.
  On a handle across a `BlobSet` it bisects the member blobs on their first timestamps and then searches one blob,
  so a search over Delta or DeltaPacked timestamps costs at most one blob's points and needs no `Materialize` first.
  On 2880 blobs of 30 points (the shape of a day at one point per second, single binary, Ryzen 9 9950X3D)
  it takes about 30 ns on a shared DeltaPacked group or a materialized handle,
  and about 0.2 µs on Delta and DeltaPacked columns of the metric's own,
  where a scan from the first point takes 45 µs on the shared group and 0.1 to 0.16 ms on the others.
  A pass of 86,400 nearest-point lookups in increasing order, each a search, the two timestamps beside its index
  and one value, costs 39 ns per lookup on a materialized handle and 137 ns on one with Chimp values left encoded;
  `slices.BinarySearch` over a flattened copy of the metric costs 29 ns.
  The timestamps must be non-decreasing over the handle.
- **`NumericMetric.TimestampsSorted()`** reports whether that holds:
  8 µs on that set when the blobs share their timestamps, whose order the decoder now records once per blob,
  and one pass over the timestamps otherwise, 0.2 ms on Delta and 0.3 ms on DeltaPacked.
- **`NumericMetric.ForEachRange`, `ForEachValuesRange` and `ForEachTimestampsRange`** walk the points
  whose index lies in `[start, end)`, clamped to the metric, starting at the blob that holds `start`:
  the blobs before a window are no longer decoded to reach it.
  The values of a 600-point window of that set take 3.6 µs wherever the window lies,
  where `ForEachValues` skipping to it takes 55 µs a tenth of the way in and 0.5 ms nine tenths of the way in.
  With `SearchTimestamp`, a time window `[begin, end]` is the range from `SearchTimestamp(begin)` to `SearchTimestamp(end+1)`,
  or to `Len()` when `end` is `math.MaxInt64`.

### Changed

- **`DecodeBlobSet` drops an input that is byte-identical to an earlier input of the same call**,
  so a blob stored or delivered twice contributes its points once and no longer makes a metric's timestamps step back.
  A set that was given such duplicates now reports fewer blobs and points.
  Blobs that overlap in time without being identical are still all kept, and `NewBlobSet` is unchanged.
- **Index lookups on a `NumericMetric` across more than nine blobs** no longer scan the blobs:
  `TimestampAt`, `ValueAt`, `TagAt` and `At` estimate the blob from the index and correct the estimate in a few steps.
  With a plain bisection of the blobs, before the estimate replaced it,
  a bisection over `TimestampAt` on a handle over 2880 blobs went from 9.6 µs to 0.75 µs.
- **A blob's metric names are decoded into one string** that every name is a part of, not one string per name:
  decoding 2880 blobs of 200 named metrics makes 37 thousand allocations, down from 611 thousand.
  A name kept after its blob is released now keeps that blob's other names alive with it, a few kilobytes.
- **Resolving a `NumericMetric` across a set** first tries, in each blob,
  the position the metric had in the blob before it, which is where it is when the blobs hold the same metrics:
  0.21 ms by name over 2880 blobs of 200 metrics, down from 0.28 ms.
- **A `NumericMetric` across a set leaves out the blobs that hold the metric without points.**
  Its points and their indices are unchanged; `TimestampAccess` and `ValueAccess` no longer count such a blob,
  and resolution allocates only when several blobs have points of the metric.
  When no blob has points, the handle is the first such blob's and is empty.
  Only a blob another writer made holds a metric without points; the encoder refuses one.
- **Walking a DeltaPacked timestamp column point by point** no longer copies the decoder's 80-byte state on every point:
  `ForEachTimestamps` over 2880 unshared 30-point columns went from 271 µs to 155 µs for half the points.

### Fixed

- **`MetricDuration` and `MetricDurationByName` on `BlobSet`, `NumericBlobSet` and `TextBlobSet`** returned 0
  when the first or the last blob holding the metric held it without points.
  They now take the two ends from the blobs that have points of it, as `NumericMetric.Duration` does.
  Only a blob another writer made holds a metric without points; the encoder refuses one.

## [1.13.0] - 2026-10-20

The library code of v1.13.0-rc4, released as v1.13.0 after testing;
only documentation changed since rc4.
Compared with v1.12.1, it adds a handle for random access to one numeric metric and `blob.Verify`,
decodes ALP faster on CPUs with AVX-512 VBMI,
allocates less when iterating and materializing,
and rejects oversized blobs at encode time and inconsistent headers at decode time.
Every API change is an addition or a deprecation, and no existing signature changed.
Encoded bytes are unchanged for every blob both versions accept.
The v1.13.0-rc1 through rc4 sections below give the details and measurements.

### Added

- **`blob.NumericMetric`**: a handle on one numeric metric of a `NumericBlob`,
  or across the numeric members of a `BlobSet`.
  It resolves the metric once, then reads by index without name hashing, index search or decoder construction per call.
  Constructors: `NumericBlob.Metric` / `MetricByName` and `BlobSet.NumericMetric` / `NumericMetricByName` (rc1).
- **`NumericMetric.Materialize`**, and **`blob.AccessClass`** (`AccessDirect`, `AccessSequential`, `AccessUnsupported`)
  with its `String` method and `NumericMetric.TimestampAccess` and `ValueAccess`,
  which report whether a lookup reads the point directly or replays the column (rc1).
- **`blob.Verify(data)`** checks that every metric of a numeric or text blob decodes completely (rc4).

### Changed

- **An encoding given for the wrong axis is reported as unsupported**, not invalid;
  the sentinel errors are unchanged (rc4).
- **The message of `errs.ErrInvalidReservedBytes`** no longer mentions extended index entries;
  match it with `errors.Is` (rc4).

### Deprecated

- **`TimestampEncodingType`** on numeric and text blobs, in favor of `TimestampEncoding`.
  It keeps working throughout v1 and will be removed in v2.0.0 (rc4).

### Fixed

- **Encoders refuse blobs they used to write unreadable or truncated** (rc3):
  a Zstd, S2 or LZ4 payload over 128 MiB before compression fails with `ErrDecompressedSizeExceedsLimit`,
  and a text blob past the uint32 offset range with `ErrBlobSizeExceedsLimit`.
  Zstd, S2 and LZ4 `Compress` can now return an error.
- **`TextDecoder` compares the data size at full width**,
  so a data section over 4 GiB no longer passes by wrapping to the header's 32-bit `DataSize` (rc3).
- **Decoders reject three header inconsistencies that no mebo encoder writes** (rc4):
  the shared-timestamps bit on a V1 numeric blob,
  an `IndexOffset` that disagrees with where the index starts,
  and non-zero reserved bytes in a text header or text index entry.

### Performance

- **`ForEach`, `ForEachValues` and `ForEachTimestamps` keep the caller's callback on the stack**,
  so a callback literal that captures locals costs no allocation per call (rc1).
- **Materialization copies each tag column once instead of every tag** (rc2).
- **DeltaPacked timestamps decode a whole column at a time** for columns of up to 8192 points:
  untagged iteration with Gorilla or Chimp values is 17–27% faster than in rc1,
  and with Raw values 48–52% faster than in v1.12.1 (rc2).
- **ALP and ALP-RLE point `ForEach` no longer allocates** for columns of up to 8192 points (rc2).
- **ALP columns decode in bulk with an AVX-512 kernel** on CPUs with AVX-512 DQ, BW and VBMI:
  `NumericBlob.Materialize` is 13% faster on ALP and 9% on ALP-RLE (rc3).

### Infrastructure

- **Decoder fuzzing in CI** covers every read path, the fused iteration loops and the ALP kernels.
  On Linux, small inputs are also decoded from memory that ends at a guard page (rc3).

### Documentation

- New design document: `docs/specs/v2-api-design.md`, the planned v2 API.

## [1.13.0-rc4] - 2026-10-12

`blob.Verify`, which checks that every metric in a blob decodes completely,
and decoders that reject three header inconsistencies no mebo encoder writes.
Encoded bytes are unchanged.
Every blob that v1.4.3 through v1.11.0 wrote in the compat fixtures still decodes and passes Verify,
and a v1.10.0 ↔ rc4 compatibility run passes in both directions.
Opening a blob gains a few constant-time header checks and one compare per text index entry;
lookups and iteration are unchanged.

### Added

- **`blob.Verify(data)`** decodes a numeric or text blob and checks that every metric decodes completely:
  each numeric timestamp, value and tag column to the metric's point count,
  and each text metric's records to its count, ending exactly where its data ends.
  Opening a blob validates structure only,
  so a truncated Gorilla, Chimp or text column used to open and then end iteration early without an error.
  Verify costs a full decode and is meant for untrusted input or diagnosis; the open path is unchanged.
  Every compat fixture encoded by v1.4.3 through v1.11.0 passes it.

### Changed

- **Encoders report an encoding given for the wrong axis as unsupported**, not invalid:
  `WithValueEncoding(format.TypeDelta)` now fails with "Delta encoding is not supported for values",
  matching what `WithTimestampEncoding` already said for value encodings,
  and a text encoder given a numeric-only timestamp encoding says so.
  Unknown encoding values still report "invalid", and `NewNumericEncoder` still wraps `errs.ErrUnsupportedEncoding`.
  Inside the library, every switch over an encoding type now lists all of them,
  so the linter flags each dispatch point that a new encoding has to handle.

### Fixed

- **Decoders reject three header inconsistencies they used to accept**, none of which any mebo encoder writes:
  - a numeric V1 blob with the shared-timestamps bit set.
    The decoder used to parse a shared timestamp table, which only V2 layouts have (`errs.ErrInvalidHeaderFlags`);
  - a header `IndexOffset` that disagrees with where the index starts, right after the metric names payload.
    The decoders read the index from the derived position while `StripMetricNames` trusts `IndexOffset`,
    so the two could read one blob differently (`errs.ErrMetricNamesExtentMismatch`);
  - non-zero reserved bytes in a text header (bytes 28–31) or a text index entry (bytes 10–11),
    which the format documents as zero (`errs.ErrInvalidReservedBytes`,
    whose message no longer names the extended index entry it was first written for).

  Blobs written by mebo itself are unaffected: the compat fixtures encoded by v1.4.3 through v1.11.0 all still decode.

### Deprecated

- **`TimestampEncodingType`** on numeric and text blobs: use `TimestampEncoding`, which returns the same value
  and pairs with `ValueEncoding`.
  It keeps working throughout v1 and will be removed in v2.0.0.

## [1.13.0-rc3] - 2026-10-11

Faster ALP decoding on CPUs with AVX-512 VBMI, decoder fuzzing in CI,
and encoders that refuse oversized blobs they used to truncate or leave unreadable.
No API changed, and encoded bytes are unchanged for every blob both versions accept.
Encoding algorithms and lookups are unchanged, and decoded values are bit-identical;
the new size checks run once per payload or blob, and Zstd, S2 and LZ4 `Compress` can now refuse input.

### Performance

- **ALP columns decode in bulk with an AVX-512 kernel on CPUs with AVX-512 DQ, BW and VBMI**
  (Ice Lake and later Intel, Zen 4 and later AMD).
  Per 8 values it makes one masked load of the group's bytes and one `VPERMB` byte shuffle,
  instead of the two qword gathers of the earlier, never-enabled kernel, which ran slower than scalar code on AMD.
  This speeds up `Materialize`, `ForEach` and `All` on ALP and ALP-RLE metrics, which decode a whole column at once;
  `ValueAt` and the other single-point lookups are unchanged.
  On a Ryzen 9 9950X3D (100 metrics × 150 points, averaged over four code layouts),
  `NumericBlob.Materialize` is 13% faster on ALP and 9% on ALP-RLE, and `ForEachValues` 8% and 5%.
  A 150-point column's `DecodeAll` is 1.9–2.1× as fast, and the unpack loop alone 4.7–6.7×.
  Code widths 59 and 61–63, which only columns spanning more than 2^58 steps produce, keep the scalar kernels,
  and so does every CPU without these extensions;
  `GODEBUG=cpu.avx512dq=off` turns the kernel off, together with the AVX-512 encode kernels.
  The kernel never loads past the column's codes,
  and leaves the last few groups to the scalar kernels when its 64-byte loads would cross into the next 4 KiB page,
  so a column ending just before unmapped memory does not pay for suppressed faults.

### Fixed

- **Compressed payloads over 128 MiB are refused at encode time.**
  Every decompressor restores at most 128 MiB, but Zstd, S2 and LZ4 `Compress` accepted any input,
  so a numeric or text blob with a larger uncompressed payload encoded without error and could never be decoded.
  `Compress` now returns `ErrDecompressedSizeExceedsLimit` instead, and `Finish` returns it wrapped.
  This also keeps every 32-byte index entry offset within its uint32 field.
- **`TextEncoder.Finish` checks the blob size.**
  Like the numeric encoder, it returns `ErrBlobSizeExceedsLimit` for a blob past the uint32 offset range,
  where it used to wrap the data size, entry offsets and index offset silently.
- **`TextDecoder` compares the data size at full width.**
  An uncompressed data section larger than 4 GiB no longer passes the size check by wrapping to the header's 32-bit `DataSize`.

### Infrastructure

- **Decoder fuzzing.**
  `FuzzNumericDecoder` and `FuzzTextDecoder` decode arbitrary bytes and drive every read path:
  iteration, `ForEach`, random access at and past the bounds, metric handles, materialization and blob sets.
  They assert that no input panics, that lookups outside a metric's length report false,
  and that the copying and borrowing decoders agree.
  On Linux, small inputs are also decoded in place from memory that ends at a guard page,
  so a read past the end of the input, assembly kernels included, fails the run.
  The seeds cover every timestamp and value encoding pair, the layout and payload options,
  every ALP bit width from 1 to 63, and DeltaPacked deltas from 1 to 8 bytes wide.
- **Fused decoder fuzzing.**
  `FuzzFusedDecoders` feeds arbitrary stream bytes and point counts straight to every fused iteration loop,
  below the blob validation the blob targets cannot get past.
  Counts run past 8192,
  so the per-point loop that DeltaPacked + Gorilla or Chimp columns of more than 8192 points take is fuzzed too,
  and on shorter columns the two loops must agree on every point both produce.
- **ALP decode fuzzing.**
  `FuzzALPDecode` builds ALP-main columns of every code width from arbitrary bytes
  and checks that `DecodeAll` with the AVX-512 kernel matches, bit for bit,
  both `DecodeAll` without it and the per-point iterator.
- **AVX-512 tests in CI.**
  The AVX-512 kernel tests skip on a CPU without the instructions, and GitHub's runners vary,
  so CI only checks the scalar ALP paths on most runs.
  A test step now reports which kind of runner it got,
  and on one with AVX-512 DQ, BW and VBMI it fails if a kernel test skips.
  The kernel's differential, guard-page and fuzz tests were run on a Ryzen 9 9950X3D.
- `make fuzz` runs each fuzz target for `FUZZ_TIME` (default 30s); CI runs it on every pull request and push to `main`.
- The unused `iter.Seq2` forms of the fused Delta/DeltaPacked + Gorilla/Chimp decoders are removed;
  the blob iterators have called the callback forms since v1.7.0.
- Every `//nolint` directive states why the finding is safe,
  and golangci-lint now requires it (`nolintlint.require-explanation`).

### Documentation

- README and package godoc: metric lookup is O(1) on the default V1 layout and O(log n) binary search on V2,
  not O(1) everywhere; the hash collision probability is per pair of names.
- `SECURITY.md`: the `unsafe` conversions and assembly kernels are length-checked and fuzzed,
  since Go's bounds checks do not cover them;
  a crafted numeric blob can decompress to about 384 MiB, and the shared-timestamp cache can add more.

## [1.13.0-rc2] - 2026-10-09

Fewer allocations when materializing tagged metrics, faster lookups on the `NumericMetric` handle,
faster iteration over DeltaPacked timestamps,
and a fix for a DeltaPacked + Raw iteration slowdown introduced in v1.13.0-rc1.
No API changed, and encoded bytes are unchanged.

### Performance

- **Materialization copies each tag column once instead of every tag.**
  Every materialization path decodes a tag column into one string and slices its tags out of it:
  `NumericBlob.Materialize`, `MaterializeMetric`, the `NumericBlobSet` materialize paths and `NumericMetric.Materialize`.
  On a 600-point Chimp metric with tags over four blobs, `MaterializeNumericMetricByName` drops from 616 to 7 allocations (12.3 → 5.9 µs),
  and a handle's `Materialize` from 610 to 5 (12.0 → 5.8 µs).
  A tag kept from a materialized result keeps its whole column alive; streaming `ForEach` still copies one string per tag.
- **`NumericMetric.Materialize` allocates at most four times** however many blobs the handle spans,
  carving every part from one array per axis and one string for all tag columns.
- **DeltaPacked timestamps with Gorilla or Chimp values iterate 17–27% faster**
  (`NumericBlob.ForEach` and `All`, `NumericBlobSet.ForEach`, `NumericMetric.ForEach`, without tags):
  columns of up to 8192 points decode their timestamps a whole column at a time into a pooled buffer.
  DeltaPacked now iterates equivalently to Delta with every compressed value codec.
  A walk that stops after the first few points costs about twice as much, since the whole timestamp column is decoded first.
- **ALP and ALP-RLE point `ForEach` no longer allocates** for columns up to 8192 points:
  both columns decode into pooled buffers (−23..−26% on 150-point metrics without tags).
- **Direct lookups on the handle are faster**: `At`'s fallback places an index once,
  `ValueAt`, `TimestampAt` and `TagAt` read the first blob's decoded slices before placing the index,
  and Raw `At` is one inlined load.
  Raw `ValueAt` + `TimestampAt` −39%, shared timestamps with Raw values −33%, Raw `At` −24%, a materialized handle −9%.

### Fixed

- **DeltaPacked + Raw iteration** (`All` and `ForEach`, shared or not, without tags, in the host's byte order)
  was 27–31% slower than v1.12.1 since v1.13.0-rc1, after the loop moved to a scalar timestamp decoder.
  It now decodes the timestamps a whole column at a time and runs 48–52% faster than v1.12.1.

### Documentation

- `docs/performance.md` regenerated from a layout-averaged run on this release;
  README and `docs/best_practices.md` drop the advice that DeltaPacked iterates slower than Delta.
- Materialization godoc: the tag cost is one string copy per tag column.
- `NumericBlob.ForEach` godoc: which combinations decode a column into a pooled buffer before the first callback.

## [1.13.0-rc1] - 2026-10-09

A handle for random access to one numeric metric, resolved once and read by index, and `ForEach` callbacks that stay on the stack.
Every addition is new API; nothing existing changed signature, and encoded bytes are unchanged.

### Added

- **`blob.NumericMetric`**: a handle on one numeric metric of a `NumericBlob`, or across the numeric members of a `BlobSet`.
  `NumericBlob.Metric` / `MetricByName` and `BlobSet.NumericMetric` / `NumericMetricByName` resolve the metric's index entries,
  payload ranges and pre-decoded shared timestamps once;
  `Len`, `Duration`, `At`, `ValueAt`, `TimestampAt` and `TagAt` then do no name hashing, index search or decoder construction per call
  and allocate nothing, and `ForEach`, `ForEachValues` and `ForEachTimestamps` walk every blob with the handle's own indices.
  On the 100-metric benchmark blob a `ValueAt` + `TimestampAt` pair costs 10.4 ns through the handle against 26.4 ns through `NumericBlob`;
  at index 599 of a 600-point metric over four blobs, 12.0 ns against 115 ns through the `BlobSet` `ByName` accessors.
- **`NumericMetric.Materialize()`** decodes only the axes a lookup would replay (Gorilla and Chimp values, Delta and DeltaPacked timestamps of a metric's own)
  and the tags, into slices the handle owns; it allocates nothing when every axis is direct and the blobs have no tags,
  costs no more than `MaterializeNumericMetricByName` (0.98× its time on a 600-point Chimp metric with tags),
  and leaves copies made before it independent.
- **`blob.AccessClass`** (`AccessDirect`, `AccessSequential`, `AccessUnsupported`) with `NumericMetric.TimestampAccess()` and `ValueAccess()`:
  whether a lookup reads the point directly or replays the column, decided by the encodings and the shared-timestamp groups.

### Performance

- **`ForEach`, `ForEachValues` and `ForEachTimestamps` no longer move the caller's callback to the heap**,
  on `NumericBlob`, `NumericBlobSet` and the handle: a callback literal that captures locals costs no allocation per call.
  ALP and ALP-RLE values still decode both columns into two slices for `ForEach`, and a tagged blob still copies each tag string.
  Tagged ALP `ForEach` is about 4× faster, walking the tags without `iter.Pull`.

### Documentation

- The materialization godoc's "~100 µs per metric" and "~5 ns per access" are replaced by measured figures with their fixture:
  about 2–5 ns per point without tags (ALP to Chimp values) plus one string copy per tagged point, and about 1 ns per accessor.
  The text-metric figures are not yet measured and are unchanged.
- `docs/best_practices.md` and the package documentation guide random access through the handle,
  with the break-even per metric instead of "roughly 100 random accesses on a dataset".
- `docs/shared_timestamps.md` describes the groups pre-decoded at open that `TimestampAt` reads,
  and that a metric with a unique timestamp sequence keeps a sequential `TimestampAt`;
  `API_STABILITY.md` qualifies the v1.12.0 note accordingly and records the v1.13.0 additions.
- New design document: `docs/specs/random-access-without-materialize.md`, with the gate results.

## [1.12.1] - 2026-10-08

Faster encoding with Gorilla and Chimp, and faster point accessors, with no change to the API or the encoded bytes.

### Performance

- **Gorilla and Chimp encoding is about 14% faster** (median over 69 layout-averaged cells, −2.0% to −20.8%).
  Every 8-byte spill stored the whole slice header back into the encoder,
  so while the garbage collector was marking each spill took a write barrier (about 7,000 per 100-metric blob);
  spills now write only the slice length.
  Output bytes are unchanged, pinned by a bit-at-a-time reference encoder in the tests.
  Gorilla is the default value encoding, so `NewDefaultNumericEncoder` users get this without changing anything.
  See `docs/specs/encoder-write-barriers-design.md`.
- **Point accessors read index entries by pointer.**
  `TimestampAt`, `ValueAt`, `TagAt`, their `ByName` forms and the `BlobSet`, `NumericBlobSet` and `TextBlobSet` forms
  used to copy the index entry (64 bytes for numeric blobs), which the CPU spilled in 8-byte stores and re-read with 16-byte loads;
  store forwarding cannot serve that, so shared-timestamp `TimestampAt` ran at one of two speeds per binary
  (about 1,630 or 2,105 ns/op on the main benchmark set).
  `ValueAt` is 42% faster on Raw, 36% on ALP and 31% on ALP-RLE; encode, decode and iterate are unchanged.
  See `docs/specs/index-entry-by-pointer-design.md`.
- **Shared-timestamp lookup is inlined.**
  The per-blob map keyed by timestamp offset became groups sorted by offset, with the first one in a field,
  so the common one-group case is a compare; shared `TimestampAt` is about 950 ns/op on the main benchmark set.

### Changed

- `make bench-report` checks the report tools and runs the layout-averaged performance report
  (`tests/measurev2/layouts.sh`: four code layouts × four rounds, pinned to one core, about 10 minutes).
- `scripts/check-encoder-hotpath.sh` verifies that the Gorilla and Chimp bit-spill path stays inlined and barrier-free;
  run it after editing those encoders (it is not part of `make test`).

### Documentation

- `docs/performance.md` is regenerated with the layout-averaged method (run of 2026-10-07);
  its speed comparisons are classified as decided, equivalent or inconclusive, and README and `docs/best_practices.md` follow it.
- DeltaPacked timestamps measured iterating 1.28–1.35× slower than Delta with Gorilla and Chimp in every layout;
  the best-practices table now says to prefer Delta unless your own measurements differ.
- New design documents: `measurev2-fast-report-runs-design.md`, `encoder-write-barriers-design.md`
  and `index-entry-by-pointer-design.md`.

## [1.12.0] - 2026-10-05

This release adds ALP-RLE, a value encoding for metrics that often hold their previous value,
and makes ALP and ALP-RLE encoding several times faster on CPUs with AVX-512.

ALP-RLE blobs cannot be read by v1.11.0 or earlier: upgrade consumers before producers write them.
ALP output is unchanged on most builds;
on builds where Go fuses multiply-add, it can differ from v1.9.0–v1.11.0 for rare values, and every build now writes the same bytes.
Decoded values are unchanged.

See [API_STABILITY.md](API_STABILITY.md#additions-and-behaviour-changes-v1120) for the details.

### Added

- **ALP-RLE value encoding** (`format.TypeALPRLE = 0x7`), selected with `WithValueEncoding(format.TypeALPRLE)`.
  It is ALP with a run-length front end:
  each column keeps a runs layout (a run-start bitmap and one ALP value per run) only when that is smaller than the plain ALP column,
  so an uncompressed column is never larger than under ALP.
  With shared DeltaPacked timestamps it is 12.8–47.5% smaller than Chimp on the four benchmark mixes.
  **Forward-incompatible addition:** readers up to v1.11.0 reject these blobs;
  blobs written with other encodings are unaffected.
  See [Best Practices § ALP or ALP-RLE?](docs/best_practices.md#alp-or-alp-rle).

### Changed

- ALP encodes faster.
  On amd64 CPUs with AVX-512DQ and POPCNT, vector kernels search ALP's exponents and check every value,
  and bit-packing and the ALP-RD cut search are faster on every target.
  On the benchmark mixes (100 metrics × 150 points), an ALP blob encodes 2.9–3.7× faster with the kernels
  and about 1–2% faster without them.
- ALP writes the same bytes on every platform.
  From v1.9.0 to v1.11.0, the compiler could fuse a multiply and an add into one FMA instruction in some builds:
  arm64, ppc64x, s390x, riscv64, loong64, and amd64 with `GOAMD64=v3` or later.
  Those builds could pick a different exponent or digit for rare values than other builds.
  Blobs written by those builds stay readable and decode to the same values;
  only the bytes written for such values change.
- `TimestampAt` on shared timestamps reads the cache built when the blob is opened,
  so it is O(1) instead of O(index) for Delta and DeltaPacked:
  at index 149 of a 150-point column it takes 21 ns instead of 168 ns.
- `ForEachValues` on ALP columns decodes each column in bulk instead of draining an iterator.
  It no longer allocates per metric, as its documentation already promised,
  and it takes 25.9% less time in the layout-averaged benchmark (100 metrics × 150 points).
  The decode buffers come from their own pool, capped at 8,192 points per buffer,
  and longer columns stream through the iterator, so memory stays bounded.

### Documentation

- `docs/performance.md` is rebuilt on calibrated mixed-metric data (four mixes calibrated to about 3.8 bytes/point for Chimp)
  and 16 data-shape profiles (the four mixes and 12 single-kind shapes), with ALP-RLE throughout;
  its encode costs reflect the AVX-512 search and say where they need AVX-512DQ.
- Best practices explain when to choose ALP-RLE and how to roll it out.
- Design specs for the ALP run-length front end and the AVX-512 (e, f) search are in `docs/specs/`.

## [1.11.0] - 2026-10-03

This release hardens every decoder against corrupt and crafted input,
fixes several encoder and decoder defects that could corrupt or misread data,
and makes iteration faster.

Encoder defaults now match their documentation (Delta timestamps and Gorilla values, no value compression),
which changes the bytes a default encoder writes and makes `ValueAt`/`TimestampAt` on such blobs sequential.
Pass Raw encodings explicitly to keep the previous output.

Blobs written by earlier versions stay readable;
decoded results change only where earlier versions misread data, such as a text timestamp of 0.

Delta iteration is faster:
`NumericBlob.ForEach` over Delta+Gorilla or Delta+Chimp takes 15–39% less time at 100–1000 points,
and `NumericBlobSet.ForEach` about 25% less.

See [API_STABILITY.md](API_STABILITY.md#behaviour-changes-v1110) for the behaviour changes and migration notes.

### Changed

- **Encoder defaults now match their documentation.**
  `blob.NewNumericEncoder` without options now writes Delta timestamps and Gorilla values
  with no compression, as the `With*` option docs and `mebo.NewDefaultNumericEncoder` state.
  It previously wrote Raw timestamps and Raw values with zstd-compressed values.
  `blob.NewTextEncoder` without options now writes Delta timestamps (data compression stays zstd).
  It previously wrote Raw timestamps.
  Callers that relied on the old bytes should pass the encodings explicitly;
  blobs written with either setting decode the same way.
  Delta timestamps and Gorilla values decode sequentially,
  so `ValueAt` and `TimestampAt` on such blobs cost O(n) per call instead of Raw's O(1).
  Pass `WithTimestampEncoding(format.TypeRaw)` and `WithValueEncoding(format.TypeRaw)`
  when random access matters more than size.
- `TimestampEncoding()` on blobs now returns the exact encoding stored in the header,
  including `format.TypeDeltaPacked`.
  It previously reported DeltaPacked as `format.TypeDelta`.
- Faster iteration over Delta timestamps:
  the decode step for one- and two-byte delta-of-deltas (regular or lightly jittered intervals) is now inlined.
  Iterating Delta+Gorilla/Chimp/Raw blobs with `All` is about 9–20% faster,
  and `NumericBlobSet.ForEachTimestamps` about 27% faster.
- `NumericBlobSet.ForEachValues` and `ForEachTimestamps` call `yield` directly instead of through an adapter closure:
  about 17% and 25% faster again, with no per-call allocations for every timestamp encoding
  and for Gorilla, Chimp and Raw values (ALP values still decode through an iterator).
  Index and early-stop semantics are unchanged.
- Per-point codec methods inline into package `blob` again, as they did before v1.9.0 moved the codecs behind an internal facade.
  In benchmarks of 100 to 1000 points, `NumericBlob.ForEach` over Delta+Gorilla or Delta+Chimp blobs takes about 15–39% less time
  (`NumericBlobSet.ForEach` about 25% less), and text encoding about 4–8% less.

### Fixed

- **DeltaPacked timestamps: interleaving `AddDataPoint` and `AddDataPoints` on one metric no longer
  corrupts the stream on AVX2 hosts.**
  When a batch of 32 or more points followed single points
  that had not yet filled a 4-value group,
  the vectorized encoder wrote its groups ahead of the pending values,
  and decoders returned wrong timestamps from that point on.
  Output depended on the encoding CPU (non-AVX2 hosts were unaffected).
  Blobs already written this way cannot be repaired by a decoder change;
  re-encode them from source data.
- **Text blobs: a Delta-encoded timestamp of exactly 0 no longer corrupts the next point.**
  The decoder treated a previous timestamp of 0 as "no previous point"
  and re-based the next delta on the blob start time,
  so `[-5, 0, 3]` decoded as `[-5, 0, StartTime+3]`.
  The encoded bytes were always correct; existing blobs now decode correctly.
- Delta timestamps: `NumericBlob.All`, `ForEach` and `Materialize` now accept a 10-byte varint
  after the first timestamp (a delta-of-delta of 2^62 or more),
  as `AllTimestamps` and `TimestampAt` already did.
  These paths previously stopped early and returned fewer points.
- `MaterializedNumericBlobSet` and `MaterializedTextBlobSet` resolve `*ByName` lookups and
  `HasMetricName` for names-free members by hashing the name,
  matching the raw set and single-blob `Materialize()`.
  They previously reported every name as missing when no member stored names.
- **Text encoder: a data point rejected for an oversized value or tag no longer leaves its
  timestamp in the stream.**
  The timestamp was written before the length check, so later valid points decoded as garbage
  and `ValueAt` could panic on the resulting blob.
- **Numeric encoder: retrying `EndMetric` after `ErrDataPointCountMismatch` no longer corrupts
  DeltaPacked timestamps or ALP values.**
  EndMetric flushed the pending DeltaPacked group and the ALP column before checking the count,
  so points added after the error were encoded out of order or dropped.
- Encoders now reject cleanly, leaving their state usable:
  - `Finish` returning `ErrMetricNotEnded` or `ErrNoMetricsAdded` no longer tears the encoder down,
    so ending the metric (or adding one) and calling `Finish` again works instead of panicking.
  - A rejected `StartMetricID` no longer locks the encoder into ID mode.
  - `AddDataPoints` with empty timestamps but non-empty values now returns a length-mismatch error.
  - `StartMetricName` rejects a name whose hash is the reserved metric ID 0
    (`ErrInvalidMetricName`), which previously corrupted the following metric.
- `NumericEncoder.MaxDataPoints()` now uses true worst-case encoded sizes
  (10-byte Delta varints, ~8.25 bytes per DeltaPacked timestamp, 77-bit Gorilla values),
  so a V1 metric at the reported limit always fits its timestamp and value payloads.
  Tags are variable-length and not covered:
  a tagged metric below the limit can still overflow the V1 tag offset.
  The reported limits are lower than before.
- Set-level `AllTags` (`NumericBlobSet`, `TextBlobSet`, `BlobSet`, and `ByName` forms) now yield
  one empty tag per point for a member without tags when another member carries tags,
  matching `TagAt` and `Materialize`.
  The encoder drops the tag flag from a blob whose tags are all empty,
  so such a member used to shift every later tag to the wrong data point.
- Text decoder: a header naming DeltaPacked timestamps (numeric-only) is now rejected with
  `ErrInvalidHeaderFlags` instead of decoding as empty metrics,
  and a Delta timestamp varint longer than 10 bytes or cut short is now `ErrInvalidTimestampData`
  instead of a garbled timestamp.
- `DecodeBlobSet` now returns `ErrInvalidMagicNumber` for an input that is neither a numeric
  nor a text blob, as its godoc states, instead of silently skipping it.
- `NumericBlobSet.ForEach*` now apply the set's metric identity, like `All*` and `ValueAt`.
  A collided ID previously yielded every colliding name's points as one series,
  and a by-name call included stripped members that belong to the other colliding name.
- `BlobSet.TimestampAt`, `TagAt` (and their `ByName` forms) and `MetricDuration*`
  now serve a metric found in numeric members from those members only,
  like `MetricLen`, `AllTimestamps` and `AllTags`.
  When the same metric also existed in text members,
  an index past the numeric points used to return a text point,
  and a single-point numeric metric reported the text members' duration.
- **Decoders reject crafted index counts instead of trusting them.**
  `Decode` now checks every entry's point count against its payload ranges
  (at least one timestamp byte per point, exactly eight bytes per raw timestamp or value,
  one tag byte per point, a non-empty value column),
  checks text entries against their data bytes,
  and requires a shared-timestamp member to have the same count as its canonical entry.
  A tiny crafted blob could previously crash the process from `Decode` or `Materialize`
  with multi-gigabyte allocations, spin for seconds, read a neighboring metric's values,
  or pair timestamps with the wrong values; these now fail with `ErrInvalidNumOfDataPoints`
  or `ErrInvalidSharedTimestampTable`.
- Further crafted-input panics fixed:
  a tag length near 2^63 overflowed the tag bounds check;
  a corrupt text length byte pushed reads past the metric's data;
  `ValueAt`, `TagAt` and `AllTags` now read only the metric's own byte range;
  and on 32-bit platforms the index size, metric name lengths, ALP column sizes, ALP exception counts and exception positions
  no longer overflow `int`.
- Further decode hardening:
  `Decode` rejects payload sections that overlap the header or index,
  ALP exception positions that are not strictly ascending and below the point count,
  and ALP columns too large to address on the current platform;
  a varint whose tenth byte overflows uint64 now fails instead of decoding as a truncated value;
  every DeltaPacked decode path now yields the same prefix for a truncated group;
  and LZ4 decompression of corrupt input no longer grows its buffer beyond 255× the input
  (a 1-byte payload previously allocated 268 MB before failing).
- Row iterators and materialization yield only complete rows when a corrupt stream holds
  fewer points than its count, instead of zero-filled timestamps, empty text values
  or empty tags for a tag stream that ends early.
- `AddFromRows` and `AddFromRowsNoTag` reject a call that exceeds the metric's remaining
  points before adding any rows.
- `EncodeMetricNames` rejects a names payload larger than a blob can address,
  and the exported shared-timestamp parsers reject a negative metric count.
- Set materialization keeps timestamps, values and tags aligned when a member decodes
  fewer points than its count from a corrupt stream, instead of shifting later points.
- Numeric decoder: a header whose payload offsets are out of order
  now returns `ErrInvalidValuePayloadOffset` or `ErrInvalidTagPayloadOffset` instead of panicking.
- ALP decoding: a column header whose exponent or factor exceeds 18,
  whose packed width exceeds 64,
  or whose ALP-RD right width is outside 48..63
  now fails `Decode()` with `ErrInvalidALPColumn`.
  An out-of-range exponent or factor previously panicked at decode time.

### Documentation

- `section` package docs now describe the actual layout:
  no padding between sections, header field positions, the V2 magics,
  the Options field's fixed little-endian byte order, the shared-timestamps bit,
  the current encoding values, and the always-zstd tag payload.
  `docs/design.md` no longer claims 8-byte payload alignment.
- Corrected godoc for `TagAt` (O(index), not O(1)),
  `NumericHeader.MetricCount` (up to 65536) and `NumericIndexEntry.TagLength`.
- Every Go example in the godoc, README and `docs/advanced_usage.md` now compiles
  against the current API (decode via `Decode()`, `Finish()` returns `[]byte`, `range` over `iter.Seq2`).
- README, API_STABILITY and CONTRIBUTING now state Go 1.25 to match `go.mod`;
  the README no longer recommends CGO (zstd is pure Go).
- Docs now state the real decoder concurrency rule, error sentinels, encoding byte costs,
  tag cost, name-lookup fallback, `MetricNames()` result per type and blob-set access costs,
  and `encoding`/`compress` package docs describe only APIs that exist.

## [1.10.0] - 2026-07-26

This release makes metric-name storage collision-safe end to end: a hash collision between two
distinct metric names (rare, but possible with a 64-bit hash over unbounded name spaces) no
longer silently merges or misattributes data. It also adds explicit control over when names are
stored, a fast in-place way to strip them back out, and zero-copy decode for the common
read-once case.

### Added

**Metric-name storage control**
- `blob.WithMetricNames()` — numeric encoder option that forces the metric-names payload on even
  when no hash collision occurs (Name mode only; `StartMetricID` returns
  `ErrMetricNamesUnavailable` once set). Previously the numeric encoder stored names only when a
  collision was detected, with no way to opt in for e.g. offline verification tooling.
- `blob.WithoutMetricNames()` — text encoder option that opts out of the text encoder's default of
  always storing metric names. A detected hash collision still forces names on regardless of this
  option.
- `blob.StripMetricNames(dst, src []byte)` and `blob.StripMetricNamesInPlace(buf []byte)` —
  remove an already-encoded blob's metric-names payload without a decode/re-encode round trip,
  when the names aren't load-bearing (no real collision present). Roughly two orders of magnitude
  cheaper than decode + re-encode, with zero-allocation validation. Dropping the names payload
  converts `HasMetricName` / `GetByName` / `*ByName` iteration from exact string match to hash
  membership (a query that hash-collides with a formerly-stored name can false-positive after
  stripping) and empties `MetricNames()`. See `docs/metric_names.md` for the full lifecycle and
  cost.
- `blob.NewNumericDecoderBorrowed` and `blob.NewTextDecoderBorrowed` — zero-copy metric-name
  decode. The decoded blob's metric names alias the input buffer instead of owning independent
  copies, removing the per-name allocations that dominate names-bearing decode cost. The caller
  must keep the input buffer alive and unmutated for the blob's lifetime; materializing the blob
  clones its names, so materialized objects are always owning. The existing `NewNumericDecoder` /
  `NewTextDecoder` constructors are unchanged and keep copying names.
- `blob.MaxMetricNamesCount` (65535) — the metric/names-count ceiling that applies when a names
  payload must be written, tighter than `MaxMetricCount` (65536) because the on-wire count is a
  `uint16`.
- `blob.MaxMetricNameLength` (65535) — the maximum length in bytes of a single metric name, now
  validated in `StartMetricName`'s preflight on both encoders (before any state mutation) rather
  than only at `Finish`. An over-long name is therefore rejected immediately instead of after the
  rest of the blob has already been encoded, and the check applies regardless of
  `WithMetricNames()` / `WithoutMetricNames()`, so identical input no longer succeeds or fails
  depending on whether names happen to be stored.

**Blob-set enumeration**
- `MetricCount()`, `MetricIDs()`, `MetricNames()` and `HasMetricID()` on `NumericBlobSet` and
  `TextBlobSet`, plus `HasMetricName()` and `DataPointCountByName()` on
  `MaterializedTextBlobSet`. These report the set's **logical** metrics (see the set-identity
  note under Changed).

**Errors**
- New `errs` sentinels for the collision-correctness work (all reachable via `errors.Is`):
  `ErrMetricNamesUnavailable`, `ErrMetricNamesExtentMismatch`, `ErrDuplicateMetricName`,
  `ErrUnsortedIndex`, `ErrTooManyMetricNames`, `ErrCollisionNotSupported`.

**Docs**
- `docs/metric_names.md` — new doc covering the metric-names lifecycle: when names are stored by
  default/option, enumeration and membership semantics, what `StripMetricNames` /
  `StripMetricNamesInPlace` drop (including the exact-negative-membership loss above), and
  measured encode, decode, by-ID-vs-by-name access, and `Materialize()` costs.

### Fixed
- Numeric metric-names payload no longer desynchronizes from the index under the V2 MetricID
  sort. Names are now recorded per metric at `EndMetric` and permuted together with their index
  entries, so a names-bearing V2 blob produced from out-of-ID-order insertion decodes correctly.
- The encoder now rejects a repeated metric name even after a hash collision has been recorded
  for that name's ID (previously the third of `(A,H),(B,H),(A,H)` was silently appended a second
  time). Decoders now reject a blob that contains the same name twice with
  `ErrDuplicateMetricName`.
- Materialized numeric/text blobs no longer collapse two distinct metrics that share a hashed ID
  (a real collision); `MaterializeMetricByName` materializes the exact entry the name resolved to
  rather than re-resolving by ID.

### Changed
- Standardized previously undefined/inconsistent behavior on a collided metric ID (two distinct
  names hashing to one ID):
  - Every ID-keyed surface (`GetByID`, `Len`, `MaterializeMetric(id)`, materialized `*At`)
    resolves a collided ID to the **first entry in index order**.
  - `MetricCount` counts **one per index entry** — a within-blob collision counts as two — on
    both raw and materialized blobs.
  - `MetricIDs()` returns **one ID per entry** in index order (a collided ID therefore appears
    twice) on both raw and materialized blobs.
  - `MetricNames()` is deterministic (index order).
- Decoders now reject a V2/V2Ext blob whose index MetricIDs are not in non-descending order with
  `ErrUnsortedIndex` at decode; equal adjacent IDs (a legitimate collision) are still accepted.
  This also repairs a latent `GetByID` binary-search miss on unsorted foreign input. mebo's own
  encoder always emits sorted V2, so no valid producer is affected.
- `regression.Analyze`/`AnalyzeWithOptions` now reject collided input (within-blob, or a
  cross-member collision of distinct names) with `ErrCollisionNotSupported` instead of silently
  collapsing it; `AnalyzeEach`/`AnalyzeEachWithOptions` reject only within-blob collisions.
- A names-bearing blob with no collision no longer eagerly builds the internal name→entry map; it
  answers `GetByName`/`HasMetricName` by hashing the query and string-comparing against the
  retained stored name, preserving exact membership.
- **Blob-set logical identity.** A blob set deliberately merges the *same* metric across time
  windows, so a set's logical identity is now the metric **name** whenever the set carries names,
  falling back to the MetricID only for names-free sets. Consequences, all previously undefined
  on collided input:
  - The same name across members remains **one** set metric (the existing cross-window merge is
    preserved unchanged). Two *different* names colliding on one ID are **two** set metrics.
  - `MetricCount`/`MetricIDs`/`MetricNames` on a set count and enumerate per **logical identity**
    (name-based when available), whereas on a single blob they count per **index entry**. The two
    scopes intentionally differ.
  - Every ID-keyed set surface resolves a collided ID to the **first colliding name in canonical
    order** (members ordered by `StartTime`, caller slice order breaking ties) and returns that
    logical metric's series merged across windows.
  - A member whose names were stripped attaches its data to the **first** colliding name only,
    rather than to every name sharing that ID.
- Materialized blob **sets** no longer concatenate two distinct colliding metrics into a single
  series. Previously `MaterializedNumericBlobSet` unioned members by ID, so a cross-member `A/H`
  plus `B/H` produced one interleaved "frankenseries" containing both metrics' points; each name
  now materializes its own series. Callers materializing sets that contain a real hash collision
  will see a different (correct) series shape.

## [1.9.0] - 2026-07-19

### Added
- Exported `errs.ErrInvalidALPScheme` and `errs.ErrInvalidALPColumn` sentinels so callers can
  identify malformed ALP blobs with `errors.Is`.

### Fixed
- ALP blob opening now rejects unknown scheme bytes, truncated column bodies, invalid
  dictionary sizes, and unsafe packed-code widths instead of silently returning incorrect
  values or panicking during later access.

### Changed
- ALP encoder (`TypeALP`): two encode-only performance changes (decode paths untouched),
  byte-identical to v1.8 output (verified against golden hashes and a 19-column cross-version
  corpus at 10M values per column; all streams remain lossless and decodable by existing
  readers):
  - Adopted the magic-number fast-round technique (`(x + 2^52+2^51) - 2^52+2^51`) in the digit
    round-trip verify pass and the (e,f) search estimator, as a hybrid: fast round for
    `|scaled| < 2^51`, with a legacy `math.Round` fallback for the rare `|scaled| >= 2^51` domain.
  - Added a hand-written AVX-512 (F+DQ) verify-pass kernel for the encoder's digit round-trip
    check, gated on a runtime CPU feature probe; falls back to the existing scalar path on
    CPUs/architectures without AVX-512DQ.
  - On AVX-512DQ hardware, end-to-end ALP encode is ~23% faster on 2-decimal-place data, ~6%
    faster on full-precision data, and ~20% faster on mixed-exception data vs v1.8
    (measured). Without AVX-512DQ, the fast-round change alone accounts for ~8%
    (2dp) / ~12% (full-precision) of that. In isolation, the AVX-512 kernel is ~11.8× faster
    than the scalar verify pass it replaces on 2dp data (an isolated-pass figure, not
    end-to-end).
- Reorganized codec implementations into focused `internal/encoding` subpackages while
  preserving stable APIs, encoded bytes, and decoding behavior.

## [1.8.0] - 2026-06-22

### Added
- `TypeALP = 0x6`: ALP (Adaptive Lossless floating-Point) value codec is now a first-class,
  user-selectable value encoding. Select it via `WithValueEncoding(format.TypeALP)` on the
  numeric encoder. ALP typically achieves 3–5× better compression than Chimp/Gorilla on
  low-decimal-precision gauge data (2–4 dp). **Forward-incompatible addition**: blobs written
  with `TypeALP` cannot be read by older mebo versions; blobs written with prior encodings are
  entirely unaffected.
- Single-column callback iteration on `NumericBlob`: `ForEachValues` / `ForEachValuesByName`
  and `ForEachTimestamps` / `ForEachTimestampsByName` — zero-allocation push equivalents of
  `AllValues` / `AllTimestamps` (identical data, with a 0-based index). Hot-path scans avoid the
  `iter.Seq` iterator-closure and escaping range-body allocations and keep the decode cursor on
  the stack.
- Callback iteration on `NumericBlobSet`: `ForEach`, `ForEachValues`, `ForEachTimestamps` and
  their `…ByName` variants — push equivalents of the set's `All` / `AllValues` / `AllTimestamps`,
  preserving the continuous global index across blobs.

### Performance
- New `ForEach*` single-column and BlobSet iterators are allocation-free on the hot path. On
  the reference workload (delta+gorilla): `NumericBlob` values −25% / timestamps −18% with
  601→2 allocs per scan; `NumericBlobSet` values −22% / timestamps −26% / data points −21%
  with 1601→102 allocs (~94% fewer). Output is byte-identical to the corresponding `All*`
  methods. Backed by new static decoders in `internal/encoding` (`FusedDeltaPackedEach`,
  `RawValuesEach`, `RawTimestampsEach`).

## [1.7.1] - 2026-06-13

### Fixed
- Security: guard `ForEach`/`ForEachByName` against a nil yield function (previously panicked on the first data point)
- Security: bounds-check index entries before slicing payloads across all iteration and random-access paths (`All`, `AllTimestamps`, `AllValues`, `AllTags`, `ForEach`, `TimestampAt`, `TagAt`) via overflow-safe `safeSlice`/`safeSuffix` helpers, so crafted or corrupt blobs return cleanly instead of panicking; also fixes a latent `offset+length` integer overflow in the existing bounds check
- Security: cap the Gorilla/Chimp zero-run drain against trailing byte padding (`GorillaValState`/`ChimpValState` `remaining`/`SetCount`), so padding bits in the final byte are no longer decoded as phantom values
- Encoder point-count integrity: advance `curPoints` only after the timestamp/value/tag writes complete in `AddDataPoint`/`AddDataPoints`, so a panic mid-write cannot leave the metric with an inflated point count
- `TextEncoder.FinishInto` now returns the caller's buffer unchanged (not `nil`) on the late index-write error, restoring the documented unchanged-`dst` contract

### Performance
- Moved the Gorilla/Chimp count cap from the per-value decode primitives to the `GorillaValState`/`ChimpValState` `Next()` wrappers (the only unbounded-drain surface), removing it from the already count-bounded bulk fused loops: ~2.7–4.1% faster full iterate-decode on 1000-point Gorilla/Chimp columns, with no allocation change and byte-identical output

## [1.7.0] - 2026-06-13

### Added
- `ForEach` callback iteration API on `NumericBlob` and `TextBlob` — zero-allocation alternative to `All()`
- `FinishInto` on encoders for buffer-reusing blob finalization (eliminates alloc on repeated encode cycles)

### Changed
- Rewrote Gorilla/Chimp bit-reader/writer with windowed reads and accumulator writes (~15% decode speedup)
- Eliminated iterator closure heap escapes in `All()` hot paths
- Eliminated payload buffer realloc churn in pool and blob encode paths

### Performance
- AVX-512 VBMI backend for packed timestamp decoding
- Fixed AVX-512 packed decoder tail guard (correctness fix under non-aligned lengths)

## [1.6.0] - 2026-04-11

### Added
- SIMD acceleration for `DeltaPacked` timestamps: AVX2 group-varint encode kernel and AVX-512 decode kernel
- `internal/arch` package for CPU/SIMD capability detection

### Changed
- Inlined varint serialization in `TimestampDeltaEncoder.WriteSlice`
- Inlined varint decode in `DecodeAll` and Chimp bulk decode paths

### Fixed
- AVX2 decode kernel: replaced AVX-512-only instructions that caused illegal instruction faults
- Security: capped decompression output size and guarded header offset casts against overflow

### Infrastructure
- CI matrix updated to test Go 1.25 and 1.26
- `GOEXPERIMENT=simd` gated on Go ≥ 1.26

## [1.5.0] - 2026-04-06

### Added
- **V2 blob format**: Chimp XOR encoding, `DeltaPacked` timestamp encoding, shared-timestamp section, sorted index
- `DecodeAll` batch decode method on all decoders
- Shared timestamp cache (`AllTimestamps`) for V2 blobs — single decode amortized across all metrics
- Adaptive index entries for V2 format
- Cross-version compatibility test harness
- `ErrEmptyBlobSet`, `ErrInvalidTimestampData`, `ErrDataSizeMismatch` sentinel errors

### Changed
- Fused multi-stream decoders to eliminate `iter.Pull` goroutine overhead
- `BlobSet.Materialize` now uses `ForEach` internally for correct tag alignment

### Fixed
- Integer overflow in `BlobSet` sort comparators
- Option precedence in `NewTaggedNumericEncoder` / `NewTaggedTextEncoder`
- Error propagation from `WithTextTimestampEncoding` and `WithTextDataCompression`
- Index offset validation in numeric and text decoders (guards against malformed blobs)
- Stale `TagOffset` deltas when dynamically disabling empty-tag encoding
- `TagAt` returns empty string (not `false`) for tagless blobs

## [1.4.3] - 2025-11-28

### Fixed
- `TimestampDeltaEncoder.Reset` did not reset internal state correctly

## [1.4.2] - 2025-11-25

### Changed
- Removed `gozstd` (cgo zstd) entirely; pure-Go zstd only

## [1.4.1] - 2025-11-25

### Changed
- Disabled cgo zstd build path in preparation for full removal

## [1.4.0] - 2025-11-03

### Added
- Helper methods on `BlobSet`: iteration, length, and accessor utilities

## [1.3.2] - 2025-10-21

### Added
- JSON stream parser for large metric datasets in `measure` tooling

## [1.3.1] - 2025-10-15

### Changed
- Optimized `TimestampDeltaEncoder` buffer estimation (fewer reallocations)
- Optimized `TimestampDeltaDecoder` inner iteration loop

## [1.3.0] - 2025-10-14

### Added
- Options API and `ChunkPPMs` metric to regression analysis package

## [1.2.0] - 2025-10-12

### Added
- `regression` package: re-encode-based compression regression analysis

## [1.1.1] - 2025-10-12

### Fixed
- `BlobSet` methods incorrectly handled tag support flags

## [1.1.0] - 2025-10-11

### Added
- Selective metric materialization for `BlobSet` (`MaterializeMetrics`)
- `AddFromRows` on encoders with encoder-level slice caching
- Typed slice pool (`internal/pool`) for efficient memory reuse

### Changed
- Optimized Gorilla decoder: batch unchanged-value detection
- Introduced varint decode fast path in timestamp delta decoder
- Timestamp delta encoder fast paths (reduced branch overhead)
- Optimized `NumericDecoder` performance
- `NumericBlob` struct field reordering for better CPU cache locality
- Removed redundant engine field from blob structs

### Fixed
- Empty tag payload handling when tags are disabled
- `TagAt` now correctly returns `true` with empty string for tagless blobs

## [1.0.0] - 2025-10-08

### Added - Core Features
- **Hash-based Metric Identification**: 64-bit xxHash64 for O(1) metric lookups
- **Columnar Storage**: Separate timestamp and value encoding for optimal compression
- **Multiple Encoding Strategies**:
  - Raw encoding for uncompressed data
  - Delta encoding for sequential data
  - Gorilla encoding for high compression ratios
- **Multiple Compression Codecs**:
  - Zstd (balanced compression and speed)
  - S2 (fast compression)
  - LZ4 (ultra-fast compression)
  - None (no compression)
- **Tag Support**: Optional metadata per data point
- **BlobSet Support**: Unified access across multiple blobs with global indexing
- **Type Support**:
  - NumericBlob for float64 metrics
  - TextBlob for string metrics

### Added - API & Packages
- `blob` package: Main encoding/decoding logic for NumericBlob and TextBlob
- `encoding` package: Timestamp and value encoding strategies
- `compress` package: Compression codec implementations
- `section` package: Internal format structures and headers
- `endian` package: Endian engine utilities
- Root package: Convenience wrappers and helper functions

### Added - Developer Experience
- **Comprehensive Examples**:
  - `blob_set_demo`: Multi-blob operations
  - `compress_demo`: Compression comparison
  - `options_demo`: Configuration patterns
- **Testing Infrastructure**:
  - Comprehensive test suite (9 packages)
  - Benchmark suite for performance validation
  - GitHub Actions CI/CD pipeline
- **Development Tools**:
  - Makefile with comprehensive targets
  - golangci-lint v2 integration
  - Automated linting and testing
- **Documentation**:
  - 723-line comprehensive README
  - Package-level godoc documentation
  - API examples with expected outputs

### Added - Performance Features
- **Zero-Allocation Iteration**: Decode and iterate without per-point allocations
- **Buffer Pooling**: Internal buffer reuse for reduced GC pressure
- **Immutable Blobs**: Thread-safe concurrent reads
- **Optimized Layouts**:
  - Empty tag optimization (saves 20-60 bytes per blob)
  - Grouped length bytes in TextBlob
  - Delta-of-delta timestamp compression

### Performance Characteristics
- **Encoding**: 25-50M operations/second
- **Decoding**: 40-100M operations/second
- **Space Efficiency**: 42% smaller than raw storage with Gorilla+Delta encoding
- **Memory Footprint**: Minimal allocations with buffer pooling

### Changed - Optimizations
- Optimized `Finish()` by removing unnecessary pooled buffer copy
- Consolidated test and benchmark cases for better maintainability
- Improved Makefile with comprehensive targets and better organization

### Changed - Refactoring
- BlobSet types now use value receivers for immutability
- Renamed `DecodeVarint` to `decodeVarint` (unexported)
- Renamed `MaterializedMetric` to `MaterializedNumericMetric` for clarity
- Changed endianness to non-exported data type for encapsulation
- Fixed buffer pool issue in ColumnarEncoder implementations

### Documentation
- Standardized godoc format across all packages
- Added comprehensive performance analysis
- Added metrics-to-points ratio analysis
- Enhanced README with design philosophy and use cases
- Added BlobSet introduction and examples
- Documented zero-allocation iteration feature

### Infrastructure
- GitHub Actions CI workflow with linting and testing
- golangci-lint v2.5.0 migration with comprehensive linting rules
- Makefile targets for test, lint, coverage, and benchmarks
- Automated version checking for linter consistency

### Dependencies
- `github.com/cespare/xxhash/v2` v2.3.0 - Hash function
- `github.com/klauspost/compress` v1.18.0 - Zstd and S2 compression
- `github.com/pierrec/lz4/v4` v4.1.22 - LZ4 compression
- `github.com/stretchr/testify` v1.10.0 - Testing utilities

### Design Philosophy
Mebo is designed for **batch processing of already-collected metrics**, not streaming ingestion:
1. Collect metrics in memory (from monitoring agents, APIs, etc.)
2. Pack metrics into blobs using Mebo encoders
3. Persist blobs to storage (databases, object stores, file systems)
4. Query blobs later by decoding on-demand

This design makes Mebo ideal for:
- Batch metric ingestion (10 seconds to 5 minutes intervals)
- Time-series databases with compressed storage
- Object storage (S3/GCS/Azure Blob)
- Metrics aggregation and ETL pipelines

### API Stability
This is the first stable release. The public API is now locked and will follow semantic versioning:
- **MAJOR**: Breaking changes (v2.0.0+)
- **MINOR**: New features, backward compatible (v1.x.0)
- **PATCH**: Bug fixes, backward compatible (v1.0.x)

The following packages have stable APIs:
- `github.com/arloliu/mebo` (root package)
- `github.com/arloliu/mebo/blob`
- `github.com/arloliu/mebo/compress`
- `github.com/arloliu/mebo/encoding`

Packages under `internal/` are not covered by stability guarantees.

### Known Limitations
- Metrics must declare data point count upfront (batch processing design)
- Maximum blob size depends on available memory
- No built-in persistence layer (bring your own storage)
- Limited to Go 1.23+ (requires latest language features)

### License
Apache License 2.0

[Unreleased]: https://github.com/arloliu/mebo/compare/v1.16.3...HEAD
[1.16.3]: https://github.com/arloliu/mebo/compare/v1.16.2...v1.16.3
[1.16.2]: https://github.com/arloliu/mebo/compare/v1.16.1...v1.16.2
[1.16.1]: https://github.com/arloliu/mebo/compare/v1.16.0...v1.16.1
[1.16.0]: https://github.com/arloliu/mebo/compare/v1.15.0...v1.16.0
[1.15.0]: https://github.com/arloliu/mebo/compare/v1.14.2...v1.15.0
[1.14.2]: https://github.com/arloliu/mebo/compare/v1.14.1...v1.14.2
[1.14.1]: https://github.com/arloliu/mebo/compare/v1.14.0...v1.14.1
[1.14.0]: https://github.com/arloliu/mebo/compare/v1.13.0...v1.14.0
[1.13.0]: https://github.com/arloliu/mebo/compare/v1.12.1...v1.13.0
[1.13.0-rc4]: https://github.com/arloliu/mebo/compare/v1.13.0-rc3...v1.13.0-rc4
[1.13.0-rc3]: https://github.com/arloliu/mebo/compare/v1.13.0-rc2...v1.13.0-rc3
[1.13.0-rc2]: https://github.com/arloliu/mebo/compare/v1.13.0-rc1...v1.13.0-rc2
[1.13.0-rc1]: https://github.com/arloliu/mebo/compare/v1.12.1...v1.13.0-rc1
[1.12.1]: https://github.com/arloliu/mebo/compare/v1.12.0...v1.12.1
[1.12.0]: https://github.com/arloliu/mebo/compare/v1.11.0...v1.12.0
[1.11.0]: https://github.com/arloliu/mebo/compare/v1.10.0...v1.11.0
[1.10.0]: https://github.com/arloliu/mebo/compare/v1.9.0...v1.10.0
[1.9.0]: https://github.com/arloliu/mebo/compare/v1.8.0...v1.9.0
[1.8.0]: https://github.com/arloliu/mebo/compare/v1.7.1...v1.8.0
[1.7.1]: https://github.com/arloliu/mebo/compare/v1.7.0...v1.7.1
[1.7.0]: https://github.com/arloliu/mebo/compare/v1.6.0...v1.7.0
[1.6.0]: https://github.com/arloliu/mebo/compare/v1.5.0...v1.6.0
[1.5.0]: https://github.com/arloliu/mebo/compare/v1.4.3...v1.5.0
[1.4.3]: https://github.com/arloliu/mebo/compare/v1.4.2...v1.4.3
[1.4.2]: https://github.com/arloliu/mebo/compare/v1.4.1...v1.4.2
[1.4.1]: https://github.com/arloliu/mebo/compare/v1.4.0...v1.4.1
[1.4.0]: https://github.com/arloliu/mebo/compare/v1.3.2...v1.4.0
[1.3.2]: https://github.com/arloliu/mebo/compare/v1.3.1...v1.3.2
[1.3.1]: https://github.com/arloliu/mebo/compare/v1.3.0...v1.3.1
[1.3.0]: https://github.com/arloliu/mebo/compare/v1.2.0...v1.3.0
[1.2.0]: https://github.com/arloliu/mebo/compare/v1.1.1...v1.2.0
[1.1.1]: https://github.com/arloliu/mebo/compare/v1.1.0...v1.1.1
[1.1.0]: https://github.com/arloliu/mebo/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/arloliu/mebo/releases/tag/v1.0.0
