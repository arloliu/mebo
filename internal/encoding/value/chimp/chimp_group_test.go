package chimp

import (
	"cmp"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"math"
	"math/bits"
	"math/rand"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/internal/arch"
	"github.com/arloliu/mebo/internal/encoding/internal/bitstream"
)

const (
	// chimpGroupDenseSlot is the first slot of generateChimpMixColumn's full-precision gauge:
	// every value changes, and none needs more than the kernel's 64-bit window.
	chimpGroupDenseSlot = 73

	// chimpGroupStressRuns is how many groups TestChimpGroup_GCAndStackMoves decodes in each variant,
	// and chimpGroupStressShortRuns how many under -short.
	chimpGroupStressRuns      = 4000
	chimpGroupStressShortRuns = 300
	// chimpGroupStressBytes is the room for one column and its read-ahead in chimpGroupDecodeOnStack's array.
	chimpGroupStressBytes = 2048

	// chimpGroupRowSentinel fills the rows a test hands the kernel, so a row the kernel wrote shows.
	chimpGroupRowSentinel = 0xA5A5A5A5A5A5A5A5
)

var (
	// chimpGroupForecasts counts the groups chimpGroupCheck compared with their GroupAdmission forecast,
	// by the forecast: entering the kernel or not.
	chimpGroupForecasts = map[bool]int{}

	// chimpGroupKernelAtStart is what GroupKernel returned when the package was initialised,
	// before any test cleared a gate: the kernel the process dispatched to.
	chimpGroupKernelAtStart = GroupKernel()

	// chimpGroupKernelsAtStart lists the kernels whose gates were true then, which are the kernels the CPU supports,
	// in the order GroupKernel asks them.
	chimpGroupKernelsAtStart = chimpGroupGatedKernels()
)

// chimpGroupStep is the decoder's state after one value, as chimpGroupTrace records it.
type chimpGroupStep struct {
	value  float64
	bitPos int    // where the next value starts
	prev   uint64 // bits of this value
	stored int    // stored leading-zero count, 65 for none
	// wide is set when the value's header and payload exceed the 64-bit window.
	// The kernel does not take such a value: it leaves, and the scalar loop reads the payload with a second window.
	wide bool
}

// chimpGroupLane is one column of a test group, placed in a buffer of its own.
type chimpGroupLane struct {
	col   []byte // encoded bytes
	count int    // the count asked for
	cut   int    // bytes dropped from the column's end; they stay in the buffer after it
	tail  int    // bytes of the payload's length after the encoded bytes
	spare int    // bytes of the payload's capacity after its length
	pre   int    // bytes of the payload before the column
}

// chimpGroupKernelCall is one call of the kernel for a test to check.
// Lane i reads encoded[i], a column followed by chimpGroupReadAhead bytes,
// and traces[i] is the scalar trace of that column.
// The lane starts in the state of its trace entry from[i], so behind from[i]+1 values.
type chimpGroupKernelCall struct {
	name    string
	encoded *[8][]byte
	traces  *[8][]chimpGroupStep
	from    [8]int
	steps   int // steps asked for
	want    int // steps the kernel must complete
}

// chimpGroupBits writes a Chimp column field by field, for the columns the encoder does not produce.
type chimpGroupBits struct {
	buf  []byte
	bits int
}

// chimpGroupGatedKernels lists the kernels whose gates are true, in the order GroupKernel asks them.
func chimpGroupGatedKernels() []string {
	var kernels []string
	if chimpGroupAVX512 {
		kernels = append(kernels, "avx512")
	}
	if chimpGroupAVX2 {
		kernels = append(kernels, "avx2")
	}

	return kernels
}

// chimpGroupCheckRequired fails tb when MEBO_REQUIRE_CHIMP_KERNEL names a kernel
// and the process did not dispatch to that kernel when it started.
// Set the variable on a runner meant to execute a kernel:
// a gate that stays false then fails the kernel tests, where they would skip their pins or run the other kernel only.
func chimpGroupCheckRequired(tb testing.TB) {
	tb.Helper()
	if want := os.Getenv("MEBO_REQUIRE_CHIMP_KERNEL"); want != "" && want != chimpGroupKernelAtStart {
		tb.Fatalf("MEBO_REQUIRE_CHIMP_KERNEL=%s, and the process started with the Chimp group kernel %q",
			want, cmp.Or(chimpGroupKernelAtStart, "none"))
	}
}

// chimpGroupKernelRuns reports whether a group decode kernel runs now: one the machine has and no test has cleared.
// Where none does, a test still compares every result with DecodeAll, and skips what it pins about the kernel.
// It fails tb as chimpGroupCheckRequired does, so those pins cannot pass by being skipped on a runner meant to run them.
func chimpGroupKernelRuns(tb testing.TB) bool {
	tb.Helper()
	chimpGroupCheckRequired(tb)

	return GroupKernel() != ""
}

// chimpGroupRequireKernel skips t when no group decode kernel runs,
// unless MEBO_REQUIRE_CHIMP_KERNEL turns that into a failure (chimpGroupKernelRuns).
func chimpGroupRequireKernel(t testing.TB) {
	t.Helper()
	if !chimpGroupKernelRuns(t) {
		t.Skip("no Chimp group decode kernel runs on this machine")
	}
}

// chimpGroupSelectKernel makes kernel, one of chimpGroupKernelsAtStart, the one the group decode dispatches to,
// and returns the function that puts the gates back.
// It only clears a gate, and only to reach a kernel whose own gate was true when the process started,
// so it never turns on a kernel the CPU lacks.
func chimpGroupSelectKernel(tb testing.TB, kernel string) (restore func()) {
	tb.Helper()
	if !slices.Contains(chimpGroupKernelsAtStart, kernel) {
		tb.Fatalf("the CPU does not support the Chimp group kernel %q", kernel)
	}
	avx512, avx2 := chimpGroupAVX512, chimpGroupAVX2
	restore = func() { chimpGroupAVX512, chimpGroupAVX2 = avx512, avx2 }
	// GroupKernel asks the AVX-512 gate first: the AVX2 kernel is reached with that gate cleared.
	if kernel == "avx2" {
		chimpGroupAVX512 = false
	}
	if got := GroupKernel(); got != kernel {
		restore()
		tb.Fatalf("the group decode dispatches to %q, want %q: a test left a gate cleared", got, kernel)
	}

	return restore
}

// chimpGroupEachKernel runs body once for every kernel the CPU supports, in a subtest named after the kernel,
// with the group decode dispatching to that kernel; the gates are put back when the subtest ends.
// On a CPU without a kernel body runs once, in a subtest named none, and skips what it pins about a kernel.
// With MEBO_REQUIRE_CHIMP_KERNEL set it fails unless the process started with that kernel (chimpGroupCheckRequired).
// A test that goes through it must not run in parallel.
func chimpGroupEachKernel(t *testing.T, body func(t *testing.T)) {
	t.Helper()
	chimpGroupCheckRequired(t)
	if len(chimpGroupKernelsAtStart) == 0 {
		t.Run("none", body)

		return
	}
	for _, kernel := range chimpGroupKernelsAtStart {
		t.Run(kernel, func(t *testing.T) {
			t.Cleanup(chimpGroupSelectKernel(t, kernel))
			body(t)
		})
	}
}

// chimpGroupLogKernel logs the kernel the group decode runs on this machine, as "chimp group kernel: <name>":
// avx512 or avx2, or none where it has no kernel.
// Every benchmark row of the group decode logs it, also a row that decodes without the kernel,
// so a measurement can check which kernel the process it timed dispatched to.
func chimpGroupLogKernel(b *testing.B) {
	b.Helper()
	b.Logf("chimp group kernel: %s", cmp.Or(GroupKernel(), "none"))
}

// chimpGroupEncode returns col as a Chimp column.
func chimpGroupEncode(col []float64) []byte {
	enc := NewNumericChimpEncoder()
	defer enc.Finish()
	enc.WriteSlice(col)

	return slices.Clone(enc.Bytes())
}

// chimpGroupFill writes a pattern over dst that no decoded column holds,
// so a comparison of whole destinations shows every write, and any value a decoder took from the destination.
func chimpGroupFill(dst []float64) {
	for j := range dst {
		dst[j] = math.Float64frombits(0x7FF8DEADBEEF0000 + uint64(j))
	}
}

// chimpGroupSameBits reports whether a and b hold the same bit patterns.
func chimpGroupSameBits(a, b []float64) bool {
	return slices.EqualFunc(a, b, func(x, y float64) bool { return math.Float64bits(x) == math.Float64bits(y) })
}

// chimpGroupTrace is the loop of NumericChimpDecoder.DecodeAll,
// kept here as a copy that records the state after every value it decodes; entry k-1 is the state after k values.
// A run of unchanged values is recorded one value at a time, each two bits further, which is how the kernel walks it.
// It also classifies every value: wide or not.
func chimpGroupTrace(data []byte, count int) []chimpGroupStep {
	totalBits := len(data) * 8
	if count == 0 || totalBits < 64 {
		return nil
	}

	prevValue := bitstream.PeekBits64(data, 0)
	bitPos := 64
	storedLeading := 65
	trace := []chimpGroupStep{{value: math.Float64frombits(prevValue), bitPos: bitPos, prev: prevValue, stored: storedLeading}}

	for len(trace) < count {
		if bitPos+2 > totalBits {
			return trace
		}

		w := bitstream.PeekBits64(data, bitPos)
		wide := false

		switch w >> 62 {
		case 0:
			pairs := bits.LeadingZeros64(w) / 2
			run := min(pairs, count-len(trace), (totalBits-bitPos)/2)
			for range run {
				bitPos += 2
				trace = append(trace, chimpGroupStep{value: math.Float64frombits(prevValue), bitPos: bitPos, prev: prevValue, stored: 65})
			}
			storedLeading = 65

			continue

		case 1:
			leading := chimpLeadingDecode[(w>>59)&0x07]
			sigBits := int(w>>53) & 0x3F
			if sigBits == 0 {
				sigBits = 64
			}
			trailingZeros := 64 - leading - sigBits
			if trailingZeros < 0 || bitPos+11+sigBits > totalBits {
				return trace
			}
			var meaningful uint64
			if sigBits <= 53 {
				meaningful = (w << 11) >> (64 - uint(sigBits))
			} else {
				meaningful = bitstream.PeekBits64(data, bitPos+11) >> (64 - uint(sigBits))
				wide = true
			}
			bitPos += 11 + sigBits
			prevValue ^= meaningful << uint(trailingZeros)
			storedLeading = 65

		case 2:
			if storedLeading > 64 {
				return trace
			}
			sigBits := 64 - storedLeading
			if bitPos+2+sigBits > totalBits {
				return trace
			}
			var meaningful uint64
			if sigBits <= 62 {
				meaningful = (w << 2) >> (64 - uint(sigBits))
			} else {
				meaningful = bitstream.PeekBits64(data, bitPos+2) >> (64 - uint(sigBits))
				wide = true
			}
			bitPos += 2 + sigBits
			prevValue ^= meaningful

		default:
			leading := chimpLeadingDecode[(w>>59)&0x07]
			sigBits := 64 - leading
			if bitPos+5+sigBits > totalBits {
				return trace
			}
			storedLeading = leading
			var meaningful uint64
			if sigBits <= 59 {
				meaningful = (w << 5) >> (64 - uint(sigBits))
			} else {
				meaningful = bitstream.PeekBits64(data, bitPos+5) >> (64 - uint(sigBits))
				wide = true
			}
			bitPos += 5 + sigBits
			prevValue ^= meaningful
		}

		trace = append(trace, chimpGroupStep{
			value: math.Float64frombits(prevValue), bitPos: bitPos, prev: prevValue, stored: storedLeading, wide: wide,
		})
	}

	return trace
}

// chimpGroupWide returns how many values of the column the kernel does not take, among the count asked for.
func chimpGroupWide(data []byte, count int) int {
	wide := 0
	for _, s := range chimpGroupTrace(data, count) {
		if s.wide {
			wide++
		}
	}

	return wide
}

// chimpGroupDense returns full-precision gauge columns of n values, one per lane, each from its own seed.
// The kernel takes every value of them, which the function checks.
func chimpGroupDense(tb testing.TB, lanes, n int, seed int64) [][]float64 {
	tb.Helper()
	cols := make([][]float64, lanes)
	for i := range cols {
		cols[i] = generateChimpMixColumn(chimpGroupDenseSlot+i, n, seed+int64(i))
		require.Zero(tb, chimpGroupWide(chimpGroupEncode(cols[i]), n), "dense column %d holds a value the kernel does not take", i)
	}

	return cols
}

// chimpGroupCheck decodes the lanes as one ColumnGroup and compares every lane with DecodeAll on the same bytes:
// the count produced and the whole destination, bit for bit.
// Every destination is longer than its count by 0 to 2 values and starts as a pattern,
// so a write past the produced count shows, and so does a decode that depends on what the destination held.
// It also compares the group with what GroupAdmission forecast for it, from the same lanes before the decode:
// where the kernel can run, the kernel takes columns exactly when Enters said it would, and as many as Add counted.
// It returns the group, for its counters.
func chimpGroupCheck(tb testing.TB, name string, lanes []chimpGroupLane, rng *rand.Rand) *ColumnGroup {
	tb.Helper()

	return chimpGroupCheckWith(tb, name, lanes, rng,
		chimpGroupSweepTuple{GroupMinColumns, chimpGroupMinLive, chimpGroupMinBitsPerValue})
}

// chimpGroupCheckWith is chimpGroupCheck with the three thresholds of the decode, and of its forecast, given.
func chimpGroupCheckWith(tb testing.TB, name string, lanes []chimpGroupLane, rng *rand.Rand, with chimpGroupSweepTuple) *ColumnGroup {
	tb.Helper()
	g := new(ColumnGroup)
	var admission GroupAdmission
	for i, l := range lanes {
		buf := make([]byte, l.pre+len(l.col)+l.tail+l.spare)
		_, _ = rng.Read(buf)
		copy(buf[l.pre:], l.col)
		g.Payload[i] = buf[:l.pre+len(l.col)+l.tail]
		g.Off[i] = l.pre
		g.Len[i] = len(l.col) - l.cut
		g.Count[i] = l.count
		g.Dst[i] = make([]float64, l.count+i%3)
		chimpGroupFill(g.Dst[i])
		admission.Add(g.Payload[i], g.Off[i], g.Len[i], g.Count[i])
	}
	g.decodeWith(len(lanes), with.minColumns, with.minLive, with.minBits)
	if chimpGroupKernelRuns(tb) {
		enters := admission.entersWith(with.minColumns, with.minBits)
		chimpGroupForecasts[enters]++
		if enters != (g.Columns > 0) || g.Columns > 0 && g.Columns != admission.columns {
			tb.Fatalf("%s: the kernel took %d columns; the forecast was %d columns, entering=%v",
				name, g.Columns, admission.columns, enters)
		}
	}

	for i := range lanes {
		want := make([]float64, len(g.Dst[i]))
		chimpGroupFill(want)
		n := NumericChimpDecoder{}.DecodeAll(g.Payload[i][g.Off[i]:g.Off[i]+g.Len[i]], g.Count[i], want)
		if g.Produced[i] != n {
			tb.Fatalf("%s: lane %d: produced %d, DecodeAll %d", name, i, g.Produced[i], n)
		}
		if !chimpGroupSameBits(g.Dst[i], want) {
			tb.Fatalf("%s: lane %d: destination differs from DecodeAll (count %d, produced %d)", name, i, g.Count[i], n)
		}
	}

	return g
}

// chimpGroupVariants returns valid as it is, truncated and with single bits flipped.
func chimpGroupVariants(rng *rand.Rand, valid []byte) map[string][]byte {
	variants := map[string][]byte{"valid": valid}
	for k := range 6 {
		if len(valid) > 1 {
			variants["truncated_"+strconv.Itoa(k)] = valid[:rng.Intn(len(valid))]
		}
		flipped := slices.Clone(valid)
		flipped[rng.Intn(len(flipped))] ^= 1 << uint(rng.Intn(8))
		variants["flipped_"+strconv.Itoa(k)] = flipped
	}
	for n := range min(len(valid), 9) {
		variants["truncated_to_"+strconv.Itoa(n)] = valid[:n]
	}

	return variants
}

// chimpGroupDecodeOnStack copies the columns into an array declared in its own frame, each followed by its read-ahead,
// and decodes them as one group into dst.
// It hands the array and the group to nothing but Decode, and returns plain values,
// so the group stays on the goroutine's stack. The compiler moves the array to the heap all the same:
// Decode stores pointers into its payloads in the group (-gcflags=-m: "moved to heap: payloads").
//
//go:noinline
func chimpGroupDecodeOnStack(columns *[8][]byte, counts *[8]int, dst *[8][]float64) (produced [8]int, calls int) {
	var (
		payloads [8][chimpGroupStressBytes]byte
		g        ColumnGroup
	)
	for i := range payloads {
		n := copy(payloads[i][:], columns[i])
		g.Payload[i] = payloads[i][:n+chimpGroupReadAhead]
		g.Len[i], g.Count[i], g.Dst[i] = n, counts[i], dst[i]
	}
	g.Decode(len(payloads))

	return g.Produced, g.Calls
}

// chimpGroupDecodeOnHeap is chimpGroupDecodeOnStack with each column in a heap payload of its own,
// which nothing but the group references.
//
//go:noinline
func chimpGroupDecodeOnHeap(columns *[8][]byte, counts *[8]int, dst *[8][]float64) (produced [8]int, calls int) {
	var g ColumnGroup
	for i := range g.Payload {
		g.Payload[i] = make([]byte, len(columns[i])+chimpGroupReadAhead)
		n := copy(g.Payload[i], columns[i])
		g.Len[i], g.Count[i], g.Dst[i] = n, counts[i], dst[i]
	}
	g.Decode(len(g.Payload))

	return g.Produced, g.Calls
}

// chimpGroupGrowStack recurses through depth frames of about 1 KiB and returns,
// which leaves the goroutine's stack grown and mostly unused, so the next collection may shrink it.
//
//go:noinline
func chimpGroupGrowStack(depth int) int {
	var frame [1024]byte
	frame[depth%len(frame)] = byte(depth)
	if depth == 0 {
		return int(frame[0])
	}

	return chimpGroupGrowStack(depth-1) + int(frame[depth%len(frame)])
}

// chimpGroupKernelCallState returns the state call starts the kernel in.
func chimpGroupKernelCallState(call *chimpGroupKernelCall) (st chimpGroupState) {
	for i := range call.encoded {
		start := call.traces[i][call.from[i]]
		st.base[i] = &call.encoded[i][0]
		st.pos[i] = uint64(start.bitPos)
		st.end[i] = uint64(len(call.encoded[i])-chimpGroupReadAhead) * 8
		st.prev[i], st.stored[i] = start.prev, uint64(start.stored)
	}

	return st
}

// chimpGroupKernelCallRun makes the call through the kernel the group decode dispatches to.
// It returns the steps the kernel completed, the state it left and the rows,
// which are one row more than the call asks for and held chimpGroupRowSentinel in every word.
func chimpGroupKernelCallRun(call *chimpGroupKernelCall) (got int, st chimpGroupState, rows []uint64) {
	st = chimpGroupKernelCallState(call)
	rows = slices.Repeat([]uint64{chimpGroupRowSentinel}, (call.steps+1)*8)
	got = chimpGroupKernel(&st, call.steps, &rows[0])

	return got, st, rows
}

// chimpGroupKernelCallCheck makes the call and pins the kernel's contract on it:
// it completes the steps the call wants, row r holds the values of step r, it writes no row it did not complete,
// it leaves base and end alone, and the state it leaves is the trace's after the same number of values.
func chimpGroupKernelCallCheck(t *testing.T, call *chimpGroupKernelCall) {
	t.Helper()
	before := chimpGroupKernelCallState(call)
	got, st, rows := chimpGroupKernelCallRun(call)
	require.Equal(t, call.want, got, "%s: steps completed of %d", call.name, call.steps)
	for i := range st.base {
		// Same compares the pointers; Equal would compare the bytes they point to.
		require.Same(t, before.base[i], st.base[i], "%s: base of lane %d", call.name, i)
	}
	require.Equal(t, before.end, st.end, call.name)
	for i := range call.encoded {
		trace := call.traces[i][call.from[i]:]
		s := trace[got]
		require.Equal(t, uint64(s.bitPos), st.pos[i], "%s: lane %d position after %d steps", call.name, i, got)
		require.Equal(t, s.prev, st.prev[i], "%s: lane %d previous value after %d steps", call.name, i, got)
		require.Equal(t, uint64(s.stored), st.stored[i], "%s: lane %d stored leading after %d steps", call.name, i, got)
		for r := range got {
			if rows[r*8+i] != trace[r+1].prev {
				t.Fatalf("%s: lane %d row %d of %d differs from DecodeAll", call.name, i, r, got)
			}
		}
	}
	if slices.ContainsFunc(rows[got*8:], func(word uint64) bool { return word != chimpGroupRowSentinel }) {
		t.Fatalf("%s: a write past the %d completed rows of %d asked for", call.name, got, call.steps)
	}
}

// chimpGroupKernelStateCalls returns the calls of TestChimpGroup_KernelState:
// for each of four groups of dense columns,
// one call from behind every lane's first value for every number of steps from 0 to chimpGroupRows.
func chimpGroupKernelStateCalls(t *testing.T) []chimpGroupKernelCall {
	t.Helper()
	rng := rand.New(rand.NewSource(41))
	dense := chimpGroupDense(t, 8, 80, 7)

	// wideAt returns a dense column whose value k is a random bit pattern.
	wideAt := func(lane, k int) []float64 {
		col := slices.Clone(dense[lane])
		col[k] = math.Float64frombits(rng.Uint64() | 1<<63)

		return col
	}
	cases := []struct {
		name string
		cols [][]float64
	}{
		{"every value taken", dense},
		{"a value wider than the window", append(slices.Clone(dense[:3]), append([][]float64{wideAt(3, 41)}, dense[4:]...)...)},
		{"a lane that ends", append(slices.Clone(dense[:6]), dense[6][:20], dense[7])},
		{"unchanged runs", append(slices.Clone(dense[:5]), slices.Repeat([]float64{2.5}, 80), dense[6], dense[7])},
	}

	calls := make([]chimpGroupKernelCall, 0, len(cases)*(chimpGroupRows+1))
	for _, tc := range cases {
		encoded, traces := new([8][]byte), new([8][]chimpGroupStep)
		limit := chimpGroupRows
		for i, col := range tc.cols {
			column := chimpGroupEncode(col)
			// The kernel is not told a count: it walks to the lane's end, zero padding bits included.
			traces[i] = chimpGroupTrace(column, math.MaxInt32)
			taken := len(traces[i]) - 1
			for k, s := range traces[i] {
				if s.wide {
					taken = k - 1

					break
				}
			}
			limit = min(limit, taken)
			encoded[i] = append(column, make([]byte, chimpGroupReadAhead)...)
		}
		if tc.name == "every value taken" {
			require.Equal(t, chimpGroupRows, limit)
		} else if tc.name != "unchanged runs" {
			require.Less(t, limit, chimpGroupRows, tc.name)
		}

		for steps := range chimpGroupRows + 1 {
			calls = append(calls, chimpGroupKernelCall{name: tc.name, encoded: encoded, traces: traces, steps: steps, want: min(steps, limit)})
		}
	}

	return calls
}

// chimpGroupDifferentialHalves compares, with DecodeAll, groups whose kernel lanes are only among lanes 0 to 3,
// only among lanes 4 to 7, or one in each half.
// The thresholds are forced to let one lane enter the kernel and stay in it,
// and the other lanes lack read-ahead, so the kernel runs their slots as copies of a live lane.
func chimpGroupDifferentialHalves(t *testing.T) {
	t.Helper()
	rng := rand.New(rand.NewSource(31))
	for _, live := range [][]int{{0, 1, 2, 3}, {4, 5, 6, 7}, {1, 6}, {3, 4}, {2}, {5}} {
		for round := range 50 {
			slot := rng.Intn(chimpMixSetColumns)
			lanes := make([]chimpGroupLane, 8)
			for i := range lanes {
				count := 30 + rng.Intn(11)
				lanes[i] = chimpGroupLane{
					col:   chimpGroupEncode(generateChimpMixColumn(slot, count, int64(round*8+i))),
					count: count, tail: rng.Intn(chimpGroupReadAhead), pre: rng.Intn(9),
				}
				if slices.Contains(live, i) {
					lanes[i].tail = chimpGroupReadAhead + rng.Intn(4)
				}
			}
			name := fmt.Sprintf("kernel lanes %v, round %d", live, round)
			g := chimpGroupCheckWith(t, name, lanes, rng, chimpGroupSweepTuple{1, 1, 0})
			if chimpGroupKernelRuns(t) {
				require.Equal(t, len(live), g.Columns, "%s: columns in the kernel", name)
				require.Positive(t, g.Steps, "%s: kernel steps", name)
			}
		}
	}
}

// chimpGroupForceBits returns payload, a field of width bits, with two of its bits replaced:
// the bit `at`, counted from the field's first bit, by hi, and the bit after it by lo.
func chimpGroupForceBits(payload uint64, width, at int, hi, lo uint64) uint64 {
	shift := uint(width - 2 - at)

	return payload&^(3<<shift) | (hi<<1|lo)<<shift
}

// chimpGroupCraft closes a column written field by field:
// it returns the buffer of a lane, which is the column's first length bytes and chimpGroupReadAhead bytes after them,
// and the scalar trace of the column, walked to its end.
// length may cut the column short of what was written; the bytes after it are then the rest of what was written,
// and random bytes follow that.
func chimpGroupCraft(rng *rand.Rand, w *chimpGroupBits, length int) ([]byte, []chimpGroupStep) {
	tail := make([]byte, chimpGroupReadAhead)
	_, _ = rng.Read(tail)
	encoded := append(slices.Clone(w.buf), tail...)[:length+chimpGroupReadAhead]

	return encoded, chimpGroupTrace(encoded[:length], math.MaxInt32)
}

// chimpGroupCraftStart begins a column for a kernel call that starts at bit offset `offset` inside a byte:
// a first value, and one flag 01 value whose width leaves the next value at that offset.
// The call then starts the lane in its trace entry 1.
func chimpGroupCraftStart(rng *rand.Rand, offset int) *chimpGroupBits {
	w := new(chimpGroupBits)
	w.put(rng.Uint64(), 64)
	// The header is 11 bits, so a payload of 5 to 12 bits ends at every offset in turn.
	w.trailing(7, 5+offset, rng.Uint64())

	return w
}

// chimpGroupKernelExitCalls returns the calls of TestChimpGroup_KernelExits.
// A call plants one value the kernel does not take in one lane, at one bit offset inside a byte,
// straight after the call's start or after six values of every flag,
// and asks for three steps more than the kernel can take.
// The other lanes hold values it takes, at offsets of their own.
// Each planted value trips one of the kernel's four reasons to leave and no other,
// so a kernel that lost that reason takes a step too many.
func chimpGroupKernelExitCalls(t *testing.T) []chimpGroupKernelCall {
	t.Helper()
	const before = 6 // values of ordinary's cycle, which leave the next value at the same bit offset
	rng := rand.New(rand.NewSource(67))
	plants := []struct {
		name string
		// write adds the value to a column in which no leading count is stored.
		write func(w *chimpGroupBits)
		// wide is set when DecodeAll takes the value, with a second window; otherwise it stops before it.
		wide bool
		// cut is how many bits of the value the column ends before, or 0 for a column that holds all of it.
		cut int
	}{
		{name: "a flag 10 with no stored leading", write: func(w *chimpGroupBits) { w.reuse(0, 0) }},
		{name: "a header and payload of 65 bits", write: func(w *chimpGroupBits) { w.trailing(0, 54, rng.Uint64()) }, wide: true},
		{name: "a count field of 0", write: func(w *chimpGroupBits) { w.trailing(0, 64, rng.Uint64()) }, wide: true},
		{name: "a flag 11 wider than the window", write: func(w *chimpGroupBits) { w.leading(0, rng.Uint64()) }, wide: true},
		{name: "a negative count of trailing zeros", write: func(w *chimpGroupBits) { w.trailing(7, 50, rng.Uint64()) }},
		{name: "a value past the lane's end", write: func(w *chimpGroupBits) { w.leading(3, rng.Uint64()) }, cut: 1},
	}

	var calls []chimpGroupKernelCall
	for _, plant := range plants {
		for lane := range 8 {
			for offset := range 8 {
				for _, taken := range []int{0, before} {
					encoded, traces := new([8][]byte), new([8][]chimpGroupStep)
					for i := range encoded {
						w := chimpGroupCraftStart(rng, (offset+3*(i-lane)+24)%8)
						if i != lane {
							w.ordinary(rng, 3*before)
							encoded[i], traces[i] = chimpGroupCraft(rng, w, len(w.buf))

							continue
						}
						w.ordinary(rng, taken)
						at := w.bits
						require.Equal(t, offset, at%8, "%s: bit offset of the planted value", plant.name)
						plant.write(w)
						length := (w.bits - plant.cut) / 8
						w.ordinary(rng, before)
						if plant.cut == 0 {
							length = len(w.buf)
						}
						encoded[i], traces[i] = chimpGroupCraft(rng, w, length)

						// The fixture holds what its name says: DecodeAll takes the values before the planted one,
						// and then takes the planted one with a second window, or stops.
						require.GreaterOrEqual(t, length*8, at, plant.name)
						require.Equal(t, at, traces[i][1+taken].bitPos, plant.name)
						if plant.wide {
							require.True(t, traces[i][2+taken].wide, "%s: DecodeAll takes the value with a second window", plant.name)
						} else {
							require.Len(t, traces[i], 2+taken, "%s: DecodeAll stops before the value", plant.name)
						}
					}
					calls = append(calls, chimpGroupKernelCall{
						name:    fmt.Sprintf("%s in lane %d at bit offset %d after %d steps", plant.name, lane, offset, taken),
						encoded: encoded, traces: traces, from: [8]int{1, 1, 1, 1, 1, 1, 1, 1}, steps: taken + 3, want: taken,
					})
				}
			}
		}
	}

	return calls
}

// TestChimpGroup_DecodeAllFrom pins decodeAllFrom, a copy of DecodeAll's loop, against DecodeAll itself.
// For every column and every number of values k that DecodeAll gets out of it,
// resuming from the state after k values must fill the same values and return the same count.
// The states come from chimpGroupTrace, which the test first checks against DecodeAll.
func TestChimpGroup_DecodeAllFrom(t *testing.T) { chimpGroupEachKernel(t, testChimpGroupDecodeAllFrom) }

// testChimpGroupDecodeAllFrom is TestChimpGroup_DecodeAllFrom with the group decode on one kernel.
func testChimpGroupDecodeAllFrom(t *testing.T) {
	rng := rand.New(rand.NewSource(17))
	columns := chimpAtEdgeColumns()
	for slot := 0; slot < chimpMixSetColumns; slot += 9 {
		for _, n := range []int{30, 150} {
			columns[fmt.Sprintf("mix_slot%d_n%d", slot, n)] = generateChimpMixColumn(slot, n, int64(slot*1000+n))
		}
	}
	dense := chimpGroupDense(t, 7, 30, 5)

	states, wide, empty := 0, 0, 0
	for _, name := range slices.Sorted(maps.Keys(columns)) {
		col := columns[name]
		variants := chimpGroupVariants(rng, chimpGroupEncode(col))
		for _, variant := range slices.Sorted(maps.Keys(variants)) {
			data := variants[variant]
			for _, count := range []int{len(col), len(col) + 3} {
				want := make([]float64, count+2)
				chimpGroupFill(want)
				n := NumericChimpDecoder{}.DecodeAll(data, count, want)

				trace := chimpGroupTrace(data, count)
				require.Len(t, trace, n, "%s/%s count %d: the trace and DecodeAll disagree on the count", name, variant, count)
				for k, s := range trace {
					if wantBits := math.Float64bits(want[k]); math.Float64bits(s.value) != wantBits || s.prev != wantBits {
						t.Fatalf("%s/%s count %d: traced value %d differs from DecodeAll", name, variant, count, k)
					}
				}

				if n == 0 {
					// No value, so no state to resume from: as a lane of a group the column must come out as DecodeAll leaves it,
					// with nothing produced and the destination untouched.
					lanes := []chimpGroupLane{{col: data, count: count, tail: chimpGroupReadAhead}}
					for i := range dense {
						lanes = append(lanes, chimpGroupLane{col: chimpGroupEncode(dense[i]), count: len(dense[i]), tail: chimpGroupReadAhead})
					}
					g := chimpGroupCheck(t, name+"/"+variant, lanes, rng)
					require.Zero(t, g.Produced[0], "%s/%s count %d", name, variant, count)
					empty++

					continue
				}

				got := make([]float64, len(want))
				for k := 1; k <= n; k++ {
					chimpGroupFill(got)
					copy(got[:k], want[:k])
					s := trace[k-1]
					m := decodeAllFrom(data, count, got, k, s.bitPos, s.prev, s.stored)
					if m != n || !chimpGroupSameBits(got, want) {
						t.Fatalf("%s/%s count %d: resumed after %d values: produced %d, DecodeAll %d, same values: %v",
							name, variant, count, k, m, n, chimpGroupSameBits(got, want))
					}
					states++
					if s.wide {
						wide++
					}
				}
			}
		}
	}
	// The columns must reach the loop's second-window branches and the columns without a value.
	require.Greater(t, states, 100_000)
	require.Greater(t, wide, 1_000)
	require.Greater(t, empty, 100)
}

// TestChimpGroup_Engages pins when the kernel runs, for how many steps and in how many calls,
// so the comparisons with DecodeAll cannot pass with the kernel idle.
// Every figure follows from the rounds: a round runs until the first live lane has its count or 64 steps are done,
// and the kernel stops when fewer than four lanes are live.
func TestChimpGroup_Engages(t *testing.T) { chimpGroupEachKernel(t, testChimpGroupEngages) }

// testChimpGroupEngages is TestChimpGroup_Engages with the group decode on one kernel.
func testChimpGroupEngages(t *testing.T) {
	chimpGroupRequireKernel(t)
	rng := rand.New(rand.NewSource(3))
	dense := chimpGroupDense(t, 8, 200, 99)
	group := func(counts []int, edit func(i int, l *chimpGroupLane)) []chimpGroupLane {
		lanes := make([]chimpGroupLane, len(counts))
		for i, c := range counts {
			lanes[i] = chimpGroupLane{col: chimpGroupEncode(dense[i][:c]), count: c, tail: chimpGroupReadAhead, pre: i * 3}
			if edit != nil {
				edit(i, &lanes[i])
			}
		}

		return lanes
	}
	expect := func(name string, lanes []chimpGroupLane, columns, steps, calls int) {
		t.Helper()
		g := chimpGroupCheck(t, name, lanes, rng)
		if g.Columns != columns || g.Steps != steps || g.Calls != calls {
			t.Fatalf("%s: the kernel took %d columns for %d steps in %d calls, want %d, %d and %d",
				name, g.Columns, g.Steps, g.Calls, columns, steps, calls)
		}
	}
	equal := []int{30, 30, 30, 30, 30, 30, 30, 30}

	// The first value of a column is read outside the kernel, so 30 values are 29 steps.
	expect("equal counts", group(equal, nil), 8, 29, 1)
	// Lanes complete at 30, 31, 33, 34 and 35 values, one round each; then three are left and the kernel stops.
	expect("counts differ", group([]int{38, 31, 40, 30, 35, 33, 34, 39}, nil), 8, 34, 5)
	// 199 steps are three rounds of 64 and one of 7.
	expect("more than one round of rows", group([]int{200, 200, 200, 200}, nil), 4, 199, 4)
	expect("four lanes", group([]int{30, 32, 34, 36}, nil), 4, 29, 1)
	expect("three lanes", group([]int{30, 32, 34}, nil), 0, 0, 0)
	expect("two-point columns", group([]int{2, 2, 2, 2, 2, 2, 2, 2}, nil), 8, 1, 1)
	expect("one-point columns stay out", group([]int{1, 30, 1, 30, 30, 30, 1, 30}, nil), 5, 29, 1)
	expect("one-point columns leave too few", group([]int{1, 30, 1, 30, 30, 1, 1, 1}, nil), 0, 0, 0)

	// Read-ahead: 16 bytes of the lane's own payload after the column, or the lane stays out.
	expect("one lane with 15 bytes of read-ahead", group(equal, func(i int, l *chimpGroupLane) {
		if i == 5 {
			l.tail = chimpGroupReadAhead - 1
		}
	}), 7, 29, 1)
	expect("no lane has read-ahead", group(equal, func(_ int, l *chimpGroupLane) { l.tail = 0 }), 0, 0, 0)
	expect("read-ahead on four lanes", group(equal, func(i int, l *chimpGroupLane) { l.tail = (i % 2) * chimpGroupReadAhead }), 4, 29, 1)
	// Bytes past the payload's length do not count, whatever its capacity.
	expect("one lane with its last byte of read-ahead in the capacity", group(equal, func(i int, l *chimpGroupLane) {
		if i == 5 {
			l.tail, l.spare = chimpGroupReadAhead-1, 64
		}
	}), 7, 29, 1)
	expect("read-ahead in the capacity only", group(equal, func(_ int, l *chimpGroupLane) { l.tail, l.spare = 0, 64 }), 0, 0, 0)

	// A lane cut short stops the kernel at its own end, however much of the buffer follows:
	// the kernel completes as many steps as DecodeAll gets values out of the cut column after the first.
	cutColumn := chimpGroupEncode(dense[2][:30])[:8+20]
	cutValues := NumericChimpDecoder{}.DecodeAll(cutColumn, 30, make([]float64, 30))
	require.Greater(t, cutValues, 2)
	require.Less(t, cutValues, 30)
	expect("lane cut short", group(equal, func(i int, l *chimpGroupLane) {
		if i == 2 {
			l.cut = len(l.col) - len(cutColumn)
		}
	}), 8, cutValues-1, 1)

	// The density rule: a group is left to the scalar loop
	// when its eligible columns average fewer than chimpGroupMinBitsPerValue bits per value after the first.
	// An unchanged value costs 2 bits.
	density := func(lanes []chimpGroupLane) float64 {
		encoded, values := 0, 0
		for _, l := range lanes {
			encoded += (len(l.col) - 8) * 8
			values += l.count - 1
		}

		return float64(encoded) / float64(values)
	}
	constant := func(i int, l *chimpGroupLane) {
		l.col = chimpGroupEncode(slices.Repeat([]float64{float64(i) + 0.5}, l.count))
	}
	expect("constant columns", group(equal, constant), 0, 0, 0)
	// Three constant lanes among dense ones do not pull the group under the threshold: the rule is per group.
	mostlyDense := group(equal, func(i int, l *chimpGroupLane) {
		if i < 3 {
			constant(i, l)
		}
	})
	require.Greater(t, density(mostlyDense), 2.0*chimpGroupMinBitsPerValue)
	expect("mostly dense", mostlyDense, 8, 29, 1)
	// A value that changes every sixth time is under the threshold, every third time over it,
	// by less than a factor of two on either side.
	changing := func(every int) func(int, *chimpGroupLane) {
		return func(i int, l *chimpGroupLane) {
			col := make([]float64, l.count)
			v := 100.25 + float64(i)
			for j := range col {
				if j%every == 0 {
					v *= 1.0001
				}
				col[j] = v
			}
			l.col = chimpGroupEncode(col)
			require.Zero(t, chimpGroupWide(l.col, l.count))
		}
	}
	counts31 := []int{31, 31, 31, 31, 31, 31, 31, 31}
	under, over := group(counts31, changing(6)), group(counts31, changing(3))
	require.Less(t, density(under), float64(chimpGroupMinBitsPerValue))
	require.Greater(t, density(under), chimpGroupMinBitsPerValue/2.0)
	require.GreaterOrEqual(t, density(over), float64(chimpGroupMinBitsPerValue))
	require.Less(t, density(over), 2.0*chimpGroupMinBitsPerValue)
	expect("one change in six", under, 0, 0, 0)
	expect("one change in three", over, 8, 30, 1)
}

// TestChimpGroup_Admission pins GroupAdmission on either side of every rule it applies.
// A column is counted when it is asked for two values or more, lies inside its payload with the 8 bytes of a first value,
// has chimpGroupReadAhead bytes of the payload's length after it, and claims no more values than it has bits.
// A group enters with GroupMinColumns counted columns that average chimpGroupMinBitsPerValue bits a value after the first.
// The payloads are zero bytes of the right length: the forecast reads none of them.
func TestChimpGroup_Admission(t *testing.T) { chimpGroupEachKernel(t, testChimpGroupAdmission) }

// testChimpGroupAdmission is TestChimpGroup_Admission with the group decode on one kernel.
func testChimpGroupAdmission(t *testing.T) {
	const (
		length = 8 + 6                   // a first value and 48 bits
		count  = 1 + 48/12               // the values those bits carry at the threshold: four after the first
		room   = chimpGroupReadAhead     // bytes of the payload after the column
		pre    = 5                       // bytes of the payload before the column
		whole  = pre + length + room     // the length of a payload the column fits with its read-ahead
		atEdge = GroupMinColumns * 6 * 8 // bits of a group of GroupMinColumns such columns
	)
	require.Equal(t, 12, chimpGroupMinBitsPerValue, "the columns below sit on a threshold of 12 bits a value")
	// The kernel runs while chimpGroupMinLive lanes are live: a group that entered with fewer would never call it.
	require.GreaterOrEqual(t, GroupMinColumns, chimpGroupMinLive, "the entry minimum against the minimum the kernel runs for")
	require.Equal(t, atEdge, chimpGroupMinBitsPerValue*GroupMinColumns*(count-1), "the group sits on the threshold")

	columns := []struct {
		name                        string
		payload, off, length, count int
		spare                       int // capacity of the payload past its length
		counted                     bool
	}{
		{name: "a column with its read-ahead", payload: whole, off: pre, length: length, count: count, counted: true},
		{name: "at the start of its payload", payload: whole - pre, off: 0, length: length, count: count, counted: true},
		{name: "two values", payload: whole, off: pre, length: length, count: 2, counted: true},
		{name: "one value", payload: whole, off: pre, length: length, count: 1},
		{name: "no value", payload: whole, off: pre, length: length, count: 0},
		{name: "a negative count", payload: whole, off: pre, length: length, count: -3},
		{name: "8 bytes and two values", payload: pre + 8 + room, off: pre, length: 8, count: 2},
		{name: "9 bytes and two values", payload: pre + 9 + room, off: pre, length: 9, count: 2, counted: true},
		{name: "7 bytes", payload: pre + 7 + room, off: pre, length: 7, count: 2},
		{name: "a negative length", payload: whole, off: pre, length: -1, count: count},
		{name: "a negative offset", payload: whole, off: -1, length: length, count: count},
		{name: "an offset past the payload", payload: whole, off: whole + 1, length: length, count: count},
		{name: "a column past the payload", payload: whole, off: pre, length: whole - pre + 1, count: count},
		{name: "one byte of read-ahead missing", payload: whole - 1, off: pre, length: length, count: count},
		{name: "the last byte of read-ahead in the capacity", payload: whole - 1, off: pre, length: length, count: count, spare: 64},
		{name: "no read-ahead", payload: pre + length, off: pre, length: length, count: count},
		{name: "as many values as bits", payload: whole, off: pre, length: length, count: 1 + 48, counted: true},
		{name: "one value more than bits", payload: whole, off: pre, length: length, count: 2 + 48},
		{name: "the largest count", payload: whole, off: pre, length: length, count: math.MaxInt},
		{name: "the largest offset", payload: whole, off: math.MaxInt, length: length, count: count},
		{name: "the largest length", payload: whole, off: pre, length: math.MaxInt, count: count},
	}
	for _, c := range columns {
		t.Run(c.name, func(t *testing.T) {
			var a GroupAdmission
			a.Add(make([]byte, c.payload, c.payload+c.spare), c.off, c.length, c.count)
			if !c.counted {
				require.Zero(t, a, "the column was counted")

				return
			}
			require.Equal(t, GroupAdmission{columns: 1, bits: (c.length - 8) * 8, values: c.count - 1}, a)
		})
	}

	payload := make([]byte, whole)
	groups := []struct {
		name   string
		counts []int // one column of length bytes per count
		short  int   // bytes taken off the first column
		enters bool
	}{
		{name: "no column"},
		{name: "one column short", counts: slices.Repeat([]int{count}, GroupMinColumns-1)},
		{name: "on the threshold", counts: slices.Repeat([]int{count}, GroupMinColumns), enters: true},
		{name: "one value over", counts: append([]int{count + 1}, slices.Repeat([]int{count}, GroupMinColumns-1)...)},
		{name: "one byte under", counts: slices.Repeat([]int{count}, GroupMinColumns), short: 1},
		{name: "one value under", counts: append([]int{count - 1}, slices.Repeat([]int{count}, GroupMinColumns-1)...), enters: true},
		{name: "eight columns on the threshold", counts: slices.Repeat([]int{count}, 8), enters: true},
		{name: "a one-value column among too few", counts: append([]int{1}, slices.Repeat([]int{count}, GroupMinColumns-1)...)},
		{
			name:   "sparse columns among dense ones",
			counts: []int{count + 2, count + 2, count - 1, count - 1, count - 1, count - 1},
			enters: true,
		},
	}
	for _, c := range groups {
		t.Run(c.name, func(t *testing.T) {
			var a GroupAdmission
			for i, n := range c.counts {
				short := 0
				if i == 0 {
					short = c.short
				}
				a.Add(payload[:whole-short], pre, length-short, n)
			}
			require.Equal(t, c.enters, a.Enters())
		})
	}
}

// TestChimpGroup_AdmissionMatchesDecode pins a group whose columns the forecast and the decode once counted differently:
// GroupMinColumns columns on the density threshold, beside columns asked for one value more than they have bits.
// Neither counts the second kind, so the first kind enters the kernel; counted, the second kind would thin the group out.
func TestChimpGroup_AdmissionMatchesDecode(t *testing.T) {
	chimpGroupEachKernel(t, testChimpGroupAdmissionMatchesDecode)
}

// testChimpGroupAdmissionMatchesDecode is TestChimpGroup_AdmissionMatchesDecode with the group decode on one kernel.
func testChimpGroupAdmissionMatchesDecode(t *testing.T) {
	lanes := make([]chimpGroupLane, 8)
	for i := range lanes {
		lanes[i] = chimpGroupLane{col: make([]byte, 8), count: 2, tail: chimpGroupReadAhead}
		if i < GroupMinColumns {
			lanes[i] = chimpGroupLane{col: make([]byte, 8+6), count: 1 + 48/chimpGroupMinBitsPerValue, tail: chimpGroupReadAhead}
		}
	}
	g := chimpGroupCheck(t, "columns that claim too much", lanes, rand.New(rand.NewSource(1)))
	if chimpGroupKernelRuns(t) {
		require.Equal(t, GroupMinColumns, g.Columns, "columns in the kernel")
	}
}

// TestChimpGroup_KernelState calls the kernel itself and pins its contract:
// it completes the steps every lane can take and no more, row r holds the values of step r,
// it writes no row it did not complete,
// and the state it leaves is the state of DecodeAll's loop after the same number of values,
// which is what lets the scalar loop take over from it.
func TestChimpGroup_KernelState(t *testing.T) { chimpGroupEachKernel(t, testChimpGroupKernelState) }

// testChimpGroupKernelState is TestChimpGroup_KernelState with the group decode on one kernel.
func testChimpGroupKernelState(t *testing.T) {
	chimpGroupRequireKernel(t)
	for _, call := range chimpGroupKernelStateCalls(t) {
		chimpGroupKernelCallCheck(t, &call)
	}
}

// TestChimpGroup_Differential compares random groups with DecodeAll, lane by lane, over the whole destination:
// undamaged columns of 30 to 40 values, and columns short of read-ahead, cut short, over-counted, under-counted
// and bit-flipped, from every kind of the monitoring mix, the edge columns and random bit patterns.
// It starts with groups whose kernel lanes sit in one half of the kernel's eight, or one in each
// (chimpGroupDifferentialHalves).
func TestChimpGroup_Differential(t *testing.T) { chimpGroupEachKernel(t, testChimpGroupDifferential) }

// testChimpGroupDifferential is TestChimpGroup_Differential with the group decode on one kernel.
func testChimpGroupDifferential(t *testing.T) {
	chimpGroupDifferentialHalves(t)
	rng := rand.New(rand.NewSource(29))
	columns, steps := 0, 0
	entering, staying := chimpGroupForecasts[true], chimpGroupForecasts[false]
	run := func(name string, lanes []chimpGroupLane) {
		t.Helper()
		g := chimpGroupCheck(t, name, lanes, rng)
		columns += g.Columns
		steps += g.Steps
	}

	// mix[slot][lane] is a column of the mix's kind `slot`, as one metric has it in eight blobs.
	var mix [chimpMixSetColumns][8][]float64
	var pool [][]float64
	for slot := range mix {
		for lane := range mix[slot] {
			mix[slot][lane] = generateChimpMixColumn(slot, 45, int64(slot*8+lane))
			pool = append(pool, mix[slot][lane])
		}
	}
	edge := chimpAtEdgeColumns()
	for _, name := range slices.Sorted(maps.Keys(edge)) {
		pool = append(pool, edge[name])
	}

	for round := range 3000 {
		n := 8
		if round%5 == 0 {
			n = 1 + rng.Intn(8)
		}
		// Every other round is one metric's undamaged columns, so whole columns pass through the kernel.
		clean := round%2 == 1
		slot := rng.Intn(len(mix))
		lanes := make([]chimpGroupLane, n)
		for i := range lanes {
			col := pool[rng.Intn(len(pool))]
			count := 1 + rng.Intn(min(len(col), 45))
			if clean {
				col = mix[slot][i]
				count = 30 + rng.Intn(11)
			}
			l := chimpGroupLane{col: chimpGroupEncode(col[:count]), count: count, tail: chimpGroupReadAhead + rng.Intn(4), pre: rng.Intn(9)}
			edit := rng.Intn(12)
			if clean {
				edit = -1
			}
			switch edit {
			case 0: // too little read-ahead, down to none
				l.tail = rng.Intn(chimpGroupReadAhead)
				l.spare = rng.Intn(2) * chimpGroupReadAhead
			case 1: // cut short, down to nothing
				l.cut = rng.Intn(len(l.col) + 1)
			case 2: // more values asked for than encoded
				l.count += 1 + rng.Intn(6)
			case 3: // flipped bits
				for range 1 + rng.Intn(3) {
					l.col[rng.Intn(len(l.col))] ^= 1 << uint(rng.Intn(8))
				}
			case 4: // fewer values asked for than encoded
				l.count = 1 + rng.Intn(l.count)
			default: // left as it is
			}
			lanes[i] = l
		}
		run("round "+strconv.Itoa(round), lanes)
	}

	// Lanes without a count or without bytes.
	full := chimpGroupEncode(pool[0])
	run("empty", []chimpGroupLane{{}, {col: full, count: 0, tail: chimpGroupReadAhead}, {col: full, count: 30, cut: len(full)}, {}})

	t.Logf("kernel: %d columns, %d steps", columns, steps)
	if !chimpGroupKernelRuns(t) {
		return
	}
	// chimpGroupCheck compared the kernel's use with the forecast of GroupAdmission in every clean round,
	// and in the other rounds whose lanes claim no more values than they have bits.
	// 82 of the mix's 100 kinds enter, so at least half of the 1,500 clean rounds do and at least a tenth do not.
	entering, staying = chimpGroupForecasts[true]-entering, chimpGroupForecasts[false]-staying
	t.Logf("forecasts compared: %d groups entering, %d staying out", entering, staying)
	if entering < 750 || staying < 150 {
		t.Fatalf("the forecast was compared for %d groups entering and %d staying out: too few", entering, staying)
	}
	// 1,500 rounds are clean, each of eight columns of at least 30 values, and 82 of the mix's 100 kinds are dense enough.
	// The floor is two thirds of that.
	if columns < 6500 || steps < 23000 {
		t.Fatalf("the kernel took %d columns for %d steps: the rounds did not exercise it", columns, steps)
	}
}

// TestChimpGroup_StateLayout pins what the kernel's memory safety rests on in the Go code:
// the lane bases are pointers the collector sees, every field is eight 64-bit lanes as the assembly loads it,
// and none of the files that build or pass the state reaches for unsafe.
func TestChimpGroup_StateLayout(t *testing.T) {
	state := reflect.TypeOf(chimpGroupState{})
	want := []struct {
		name string
		typ  reflect.Type
	}{
		{"base", reflect.TypeOf([8]*byte{})},
		{"pos", reflect.TypeOf([8]uint64{})},
		{"end", reflect.TypeOf([8]uint64{})},
		{"prev", reflect.TypeOf([8]uint64{})},
		{"stored", reflect.TypeOf([8]uint64{})},
	}
	require.Equal(t, len(want), state.NumField())
	for i, w := range want {
		f := state.Field(i)
		require.Equal(t, w.name, f.Name)
		require.Equal(t, w.typ, f.Type, "chimpGroupState.%s", w.name)
		if runtime.GOARCH == "amd64" {
			// The kernel addresses the fields at these offsets; a 32-bit build has narrower pointers and no kernel.
			require.Equal(t, uintptr(i*64), f.Offset, "chimpGroupState.%s", w.name)
		}
	}

	for _, file := range []string{"chimp_group.go", "chimp_decsimd_amd64.go", "chimp_decsimd_noasm.go"} {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range parsed.Imports {
			require.NotEqual(t, `"unsafe"`, imp.Path.Value, "%s imports unsafe", file)
		}
	}
}

// TestChimpGroup_GCAndStackMoves decodes groups of eight columns of 130 to 200 values, several kernel calls each,
// while two other goroutines allocate and run the collector in a loop, at GOGC=1.
// The group, with the lane bases and the kernel's rows, lies on the goroutine's stack:
// before each Decode the goroutine recurses deep and returns, so its stack is grown and due to shrink,
// and a shrink moves the group.
// In the first variant the columns are copied into an array of the decoding frame, which a base held as an integer
// would leave on the stack; with the bases held as pointers the compiler moves it to the heap.
// In the second each payload is a heap object of its own, which nothing but the group references.
// Every result is compared with DecodeAll on heap copies of the columns.
// The test is supplementary: it cannot show that a stack moved, or a collection ran, between two kernel calls.
func TestChimpGroup_GCAndStackMoves(t *testing.T) {
	chimpGroupEachKernel(t, testChimpGroupGCAndStackMoves)
}

// testChimpGroupGCAndStackMoves is TestChimpGroup_GCAndStackMoves with the group decode on one kernel.
func testChimpGroupGCAndStackMoves(t *testing.T) {
	chimpGroupRequireKernel(t)
	runs := chimpGroupStressRuns
	if testing.Short() {
		runs = chimpGroupStressShortRuns
	}

	var (
		columns      [8][]byte
		counts       [8]int
		want         [8][]float64
		wantProduced [8]int
	)
	for i, col := range chimpGroupDense(t, 8, 200, 61) {
		counts[i] = 130 + 10*i
		columns[i] = chimpGroupEncode(col[:counts[i]])
		require.LessOrEqual(t, len(columns[i])+chimpGroupReadAhead, chimpGroupStressBytes, "column %d", i)
		want[i] = make([]float64, counts[i]+1)
		chimpGroupFill(want[i])
		wantProduced[i] = NumericChimpDecoder{}.DecodeAll(slices.Clone(columns[i]), counts[i], want[i])
		require.Equal(t, counts[i], wantProduced[i], "column %d", i)
	}

	defer debug.SetGCPercent(debug.SetGCPercent(1))
	var (
		stop atomic.Bool
		wg   sync.WaitGroup
	)
	for range 2 {
		wg.Go(func() {
			garbage := make([][]byte, 64)
			for n := 0; !stop.Load(); n++ {
				garbage[n%len(garbage)] = make([]byte, 512+n%4096)
				if n%8 == 0 {
					runtime.GC()
				}
			}
		})
	}
	defer func() {
		stop.Store(true)
		wg.Wait()
	}()

	for _, variant := range []struct {
		name   string
		decode func(columns *[8][]byte, counts *[8]int, dst *[8][]float64) ([8]int, int)
	}{
		{"payloads in an array of the frame", chimpGroupDecodeOnStack},
		{"payloads on the heap", chimpGroupDecodeOnHeap},
	} {
		var dst [8][]float64
		for i := range dst {
			dst[i] = make([]float64, counts[i]+1)
		}
		for run := range runs {
			for i := range dst {
				chimpGroupFill(dst[i])
			}
			chimpGroupGrowStack(64 + run%64)
			produced, calls := variant.decode(&columns, &counts, &dst)
			if produced != wantProduced || calls < 2 {
				t.Fatalf("%s, run %d: produced %v in %d kernel calls, want %v in two or more", variant.name, run, produced, calls, wantProduced)
			}
			for i := range dst {
				if !chimpGroupSameBits(dst[i], want[i]) {
					t.Fatalf("%s, run %d: lane %d differs from DecodeAll", variant.name, run, i)
				}
			}
		}
	}
}

// TestChimpGroup_Dispatch requires the kernel the process started with to be the one the CPU's features imply:
// avx512 with AVX-512 DQ and BW, else avx2 with AVX2, else none.
// A gate that a change broke fails here, where the other tests would run the other kernel only, or skip their pins.
func TestChimpGroup_Dispatch(t *testing.T) {
	chimpGroupCheckRequired(t)
	want, kernels := "", []string(nil)
	if arch.X86HasAVX2() {
		want, kernels = "avx2", []string{"avx2"}
	}
	if arch.X86HasAVX512DQ() && arch.X86HasAVX512BW() {
		want, kernels = "avx512", append([]string{"avx512"}, kernels...)
	}
	t.Logf("chimp group kernel at start: %s", cmp.Or(chimpGroupKernelAtStart, "none"))
	require.Equal(t, want, chimpGroupKernelAtStart, "the kernel the process started with")
	require.Equal(t, kernels, chimpGroupKernelsAtStart, "the kernels whose gates were true at the start")
	require.Equal(t, want, GroupKernel(), "the kernel now: a test left a gate cleared")
	require.Equal(t, want != "", GroupDecodeEnabled())
}

// TestChimpGroup_KernelExits calls the kernel itself on columns written field by field,
// and pins each of its four reasons to leave before a step, on its own, in each of the eight lanes,
// at every bit offset inside a byte, after no completed step and after six:
// a flag 10 with no stored leading, straight after a flag 01 and straight after a flag 00;
// a header and payload wider than the window, at 65 bits where the six values before it include one of exactly 64,
// with a count field of 0, which means 64, and as a flag 11;
// a negative count of trailing zeros; and a value that ends past its lane's end.
// The kernel must complete the steps before the value and no more, write no row past them,
// and leave every lane in the state of DecodeAll's loop after as many values.
func TestChimpGroup_KernelExits(t *testing.T) { chimpGroupEachKernel(t, testChimpGroupKernelExits) }

// testChimpGroupKernelExits is TestChimpGroup_KernelExits with the group decode on one kernel.
func testChimpGroupKernelExits(t *testing.T) {
	chimpGroupRequireKernel(t)
	for _, call := range chimpGroupKernelExitCalls(t) {
		chimpGroupKernelCallCheck(t, &call)
	}
}

// TestChimpGroup_KernelMasks pins how the kernel tells the four flags apart and what each flag selects,
// on columns written field by field.
// A flag is the window's two top bits.
// In the first group every lane holds values of all four flags
// whose windows have bit 31 and bit 30 set and clear in every combination,
// so a flag read from the low half of a window shows.
// The other groups hold a flag 10 straight after a flag 11, which it takes under that value's leading count,
// and straight after a flag 01 and a flag 00, where no leading count is stored and it must leave.
// Lanes 0 to 3 and lanes 4 to 7 use different leading buckets, so a count that crossed from one half to the other shows.
// Every group is checked twice: the kernel's rows and state against the scalar trace,
// and the group decode, which continues in the scalar loop, against DecodeAll.
func TestChimpGroup_KernelMasks(t *testing.T) { chimpGroupEachKernel(t, testChimpGroupKernelMasks) }

// testChimpGroupKernelMasks is TestChimpGroup_KernelMasks with the group decode on one kernel.
func testChimpGroupKernelMasks(t *testing.T) {
	chimpGroupRequireKernel(t)
	rng := rand.New(rand.NewSource(83))
	buckets := [2][2]int{{1, 3}, {5, 7}}
	start := [8]int{1, 1, 1, 1, 1, 1, 1, 1}
	// check runs the kernel for steps steps from behind each lane's second value, of which it must complete want,
	// and then decodes the same columns as a group in which a single lane may enter the kernel.
	check := func(name string, encoded *[8][]byte, traces *[8][]chimpGroupStep, steps, want int) *ColumnGroup {
		t.Helper()
		chimpGroupKernelCallCheck(t, &chimpGroupKernelCall{name: name, encoded: encoded, traces: traces, from: start, steps: steps, want: want})
		lanes := make([]chimpGroupLane, 8)
		for i := range lanes {
			// One value more than the column holds, so the scalar loop walks to the column's end.
			lanes[i] = chimpGroupLane{
				col: encoded[i][:len(encoded[i])-chimpGroupReadAhead], count: len(traces[i]) + 1, tail: chimpGroupReadAhead,
			}
		}
		g := chimpGroupCheckWith(t, name, lanes, rng, chimpGroupSweepTuple{1, 1, 0})
		require.Equal(t, 8, g.Columns, "%s: columns in the kernel", name)

		return g
	}

	encoded, traces := new([8][]byte), new([8][]chimpGroupStep)
	values := 0
	for i := range encoded {
		w := chimpGroupCraftStart(rng, i)
		values = w.everyFlag(rng, buckets[i/4], 5*i)
		encoded[i], traces[i] = chimpGroupCraft(rng, w, len(w.buf))
	}
	check("every flag", encoded, traces, values, values)
	for i := range encoded {
		var seen [4][2][2]bool
		for _, s := range traces[i][1 : 1+values] {
			window := bitstream.PeekBits64(encoded[i], s.bitPos)
			seen[window>>62][window>>31&1][window>>30&1] = true
		}
		for flag := range seen {
			require.Equal(t, [2][2]bool{{true, true}, {true, true}}, seen[flag],
				"lane %d: the settings of bits 31 and 30 in the windows of flag %02b", i, flag)
		}
	}

	sequences := []struct {
		name string
		// between writes what stands between the flag 11 and the flag 10.
		between func(w *chimpGroupBits, bucket int)
		// taken is the number of steps the kernel completes of the four it is asked for.
		taken int
	}{
		{"flag 11 then 10", func(*chimpGroupBits, int) {}, 4},
		{"flag 01 then 10", func(w *chimpGroupBits, bucket int) { w.trailing(bucket, 30, rng.Uint64()) }, 2},
		{"flag 00 then 10", func(w *chimpGroupBits, _ int) { w.same() }, 2},
	}
	for _, seq := range sequences {
		encoded, traces := new([8][]byte), new([8][]chimpGroupStep)
		whole := math.MaxInt
		for i := range encoded {
			w := chimpGroupCraftStart(rng, 7-i)
			for _, bucket := range buckets[i/4] {
				w.leading(bucket, rng.Uint64())
				seq.between(w, bucket)
				w.reuse(64-chimpLeadingDecode[bucket], rng.Uint64())
			}
			w.ordinary(rng, 6)
			encoded[i], traces[i] = chimpGroupCraft(rng, w, len(w.buf))
			whole = min(whole, len(traces[i])-1)
		}
		g := check(seq.name, encoded, traces, 4, seq.taken)
		// The group decode enters behind the first value, one value before the direct call:
		// it leaves where that call does, or walks the shortest column to its end when the kernel takes every value.
		steps := 1 + seq.taken
		if seq.taken == 4 {
			steps = whole
		}
		require.Equal(t, steps, g.Steps, "%s: kernel steps of the group decode", seq.name)
		require.Equal(t, 1, g.Calls, "%s: kernel calls of the group decode", seq.name)
	}
}

// TestChimpGroup_KernelZeroSteps asks the kernel for no step, with no row to write and no payload to read:
// it must return 0, leave the state as it was, and touch neither,
// which a nil row pointer and nil bases would turn into a fault.
func TestChimpGroup_KernelZeroSteps(t *testing.T) {
	chimpGroupEachKernel(t, func(t *testing.T) {
		var st chimpGroupState
		for i := range st.pos {
			st.pos[i], st.end[i] = uint64(64+i), uint64(640+8*i)
			st.prev[i], st.stored[i] = 0x4000000000000000+uint64(i), uint64(chimpLeadingDecode[i])
		}
		st.stored[7] = 65
		before := st
		require.Zero(t, chimpGroupKernel(&st, 0, nil))
		require.Equal(t, before, st)
	})
}

// TestChimpGroup_KernelsAgree runs both kernels, on a CPU that has both, from the same states,
// and requires the same steps completed, the same rows and the same state from each:
// on every call of TestChimpGroup_KernelState and of TestChimpGroup_KernelExits.
func TestChimpGroup_KernelsAgree(t *testing.T) {
	chimpGroupCheckRequired(t)
	if len(chimpGroupKernelsAtStart) < 2 {
		t.Skip("the CPU does not support two Chimp group kernels")
	}
	for _, call := range append(chimpGroupKernelStateCalls(t), chimpGroupKernelExitCalls(t)...) {
		var (
			got  [2]int
			st   [2]chimpGroupState
			rows [2][]uint64
		)
		for k, kernel := range chimpGroupKernelsAtStart[:2] {
			restore := chimpGroupSelectKernel(t, kernel)
			got[k], st[k], rows[k] = chimpGroupKernelCallRun(&call)
			restore()
		}
		require.Equal(t, got[0], got[1], "%s: steps completed of %d", call.name, call.steps)
		require.Equal(t, rows[0], rows[1], "%s: rows", call.name)
		require.Equal(t, st[0], st[1], "%s: state", call.name)
	}
}

// TestChimpGroup_KernelIdentity shows which assembly body chimpGroupKernel reaches under each kernel's name.
// The name alone cannot: GroupKernel and chimpGroupKernel are two switches, and the kernels agree on every valid input.
// They differ on one input outside the caller's preconditions, a lane end of 1<<63:
// the AVX-512 kernel compares the next position with it unsigned and takes the step,
// and the AVX2 kernel compares signed and takes none.
// Every lane repeats one value, so the step asked for is a flag 00, which both kernels take with the true end,
// and it reads inside the lanes' buffers whatever the end says.
func TestChimpGroup_KernelIdentity(t *testing.T) {
	chimpGroupEachKernel(t, testChimpGroupKernelIdentity)
}

// testChimpGroupKernelIdentity is TestChimpGroup_KernelIdentity with the group decode on one kernel.
func testChimpGroupKernelIdentity(t *testing.T) {
	chimpGroupRequireKernel(t)
	var encoded [8][]byte
	for i := range encoded {
		column := chimpGroupEncode(slices.Repeat([]float64{float64(i) + 0.5}, 3))
		encoded[i] = append(column, make([]byte, chimpGroupReadAhead)...)
	}
	state := func() (st chimpGroupState) {
		for i := range encoded {
			st.base[i] = &encoded[i][0]
			st.pos[i] = 64
			st.end[i] = uint64(len(encoded[i])-chimpGroupReadAhead) * 8
			st.prev[i], st.stored[i] = bitstream.PeekBits64(encoded[i], 0), 65
		}

		return st
	}
	var rows [8]uint64

	st := state()
	require.Equal(t, 1, chimpGroupKernel(&st, 1, &rows[0]), "steps completed with the lanes' true ends")

	st = state()
	for i := range st.end {
		st.end[i] = 1 << 63
	}
	want := map[string]int{"avx512": 1, "avx2": 0}[GroupKernel()]
	require.Equal(t, want, chimpGroupKernel(&st, 1, &rows[0]),
		"steps completed with every end at 1<<63: the %s kernel does not run the assembly of its name", GroupKernel())
}

// put appends the low width bits of v, the highest first.
func (w *chimpGroupBits) put(v uint64, width int) {
	for k := width - 1; k >= 0; k-- {
		if w.bits%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		w.buf[w.bits/8] |= byte(v>>uint(k)&1) << uint(7-w.bits%8)
		w.bits++
	}
}

// same writes a flag 00: the value is unchanged.
func (w *chimpGroupBits) same() {
	w.put(0, 2)
}

// trailing writes a flag 01: a leading bucket, a count of 1 to 64 significant bits, whose field holds 0 for 64,
// and that many bits of payload.
func (w *chimpGroupBits) trailing(bucket, count int, payload uint64) {
	w.put(1, 2)
	w.put(uint64(bucket), 3)
	w.put(uint64(count), 6)
	w.put(payload, count)
}

// reuse writes a flag 10 and width bits of payload: 64 less the stored leading count, or none where no count is stored.
func (w *chimpGroupBits) reuse(width int, payload uint64) {
	w.put(2, 2)
	w.put(payload, width)
}

// leading writes a flag 11: a leading bucket, and the payload under that bucket's leading count.
func (w *chimpGroupBits) leading(bucket int, payload uint64) {
	w.put(3, 2)
	w.put(uint64(bucket), 3)
	w.put(payload, 64-chimpLeadingDecode[bucket])
}

// ordinary writes n values the kernel takes, with random payloads, in a cycle of six that holds every flag:
// a flag 11, a flag 10 under its leading count, a flag 01 whose header and payload are exactly 64 bits,
// a flag 11 of another bucket, a flag 10 and a flag 00.
// A cycle is 288 bits, so it leaves the next value at the bit offset it started at, with no leading count stored.
func (w *chimpGroupBits) ordinary(rng *rand.Rand, n int) {
	for k := range n {
		switch k % 6 {
		case 0:
			w.leading(3, rng.Uint64())
		case 1:
			w.reuse(64-chimpLeadingDecode[3], rng.Uint64())
		case 2:
			w.trailing(0, 53, rng.Uint64())
		case 3:
			w.leading(1, rng.Uint64())
		case 4:
			w.reuse(64-chimpLeadingDecode[1], rng.Uint64())
		default:
			w.same()
		}
	}
}

// everyFlag writes values of all four flags whose 64-bit windows hold bit 31 and bit 30 in every combination,
// which is bits 32 and 33 of the stream counted from the value's first bit, and returns how many values it wrote.
// For each flag and each setting of the two bits it writes one value with those bits forced in its payload.
// A flag 00 has no payload: the flag 11 that follows it carries its two bits.
// A flag 10 needs a stored leading count: a flag 11 goes before it, or a flag 10 where a count is stored already.
// The settings are taken in an order that starts at first, and the kernel takes every value.
// buckets are the leading buckets its flag 11 and flag 01 values alternate between.
func (w *chimpGroupBits) everyFlag(rng *rand.Rand, buckets [2]int, first int) int {
	values, stored := 0, 65
	lead := func(payload uint64) {
		bucket := buckets[values%2]
		stored = chimpLeadingDecode[bucket]
		w.leading(bucket, payload)
		values++
	}
	for k := range 16 {
		setting := (first + k) % 16
		hi, lo := uint64(setting>>2&1), uint64(setting>>3&1)
		switch setting & 3 {
		case 0:
			w.same()
			values++
			lead(chimpGroupForceBits(rng.Uint64(), 64-chimpLeadingDecode[buckets[values%2]], 32-2-5, hi, lo))
		case 1:
			count := 24 + rng.Intn(17)
			w.trailing(buckets[values%2], count, chimpGroupForceBits(rng.Uint64(), count, 32-11, hi, lo))
			values++
			stored = 65
		case 2:
			if stored == 65 {
				lead(rng.Uint64())
			} else {
				w.reuse(64-stored, rng.Uint64())
				values++
			}
			w.reuse(64-stored, chimpGroupForceBits(rng.Uint64(), 64-stored, 32-2, hi, lo))
			values++
		default:
			lead(chimpGroupForceBits(rng.Uint64(), 64-chimpLeadingDecode[buckets[values%2]], 32-5, hi, lo))
		}
	}

	return values
}
