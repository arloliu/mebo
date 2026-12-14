package chimp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/arloliu/mebo/internal/arch"
	"github.com/arloliu/mebo/internal/pool"
)

var (
	// chimpEncodeKernelAtStart is chimpEncodeKernelOn when the package was initialised, before any test cleared it:
	// whether the process encodes with the kernel.
	chimpEncodeKernelAtStart = chimpEncodeKernelOn

	// chimpEncodeAtInit is the state after a WriteSlice of a short column while the package's variables are initialised,
	// where a variable that the kernel reads may not be ready yet.
	// The column is short and Bytes is not called, so a broken kernel fails the test that compares it, not the process.
	chimpEncodeAtInit = chimpEncodeStateAfter(generateChimpMixColumn(80, 4, 1))
)

// chimpEncodeLeadingCounts are the stored leading counts an encoder can hold: the rounded counts, and 65 for none.
var chimpEncodeLeadingCounts = []int{0, 8, 12, 16, 18, 20, 22, 24, 65}

// chimpEncodeState is the whole state of an encoder, read from its fields.
type chimpEncodeState struct {
	buf                []byte
	bitBuf, prevValue  uint64
	bitCount, count    int
	storedLeadingZeros int
	firstValue         bool
}

// chimpEncodeKernelState is the part of an encoder's state the assembly reads and writes.
type chimpEncodeKernelState struct {
	bitBuf, prevValue  uint64
	bitCount           int
	storedLeadingZeros int
}

// chimpEncodeKernelCase is one direct call of the assembly: the state it starts from and the values it encodes.
type chimpEncodeKernelCase struct {
	name   string
	state  chimpEncodeKernelState
	values []float64
}

// chimpEncodeStateOf returns e's whole state.
func chimpEncodeStateOf(e *NumericChimpEncoder) chimpEncodeState {
	return chimpEncodeState{
		buf:                slices.Clone(e.buf.B),
		bitBuf:             e.bitBuf,
		prevValue:          e.prevValue,
		bitCount:           e.bitCount,
		count:              e.count,
		storedLeadingZeros: e.storedLeadingZeros,
		firstValue:         e.firstValue,
	}
}

// chimpEncodeStateAfter returns the whole state of a new encoder after a WriteSlice of col.
func chimpEncodeStateAfter(col []float64) chimpEncodeState {
	e := NewNumericChimpEncoder()
	defer e.Finish()
	e.WriteSlice(col)

	return chimpEncodeStateOf(e)
}

// chimpEncodeWithoutKernel runs f with the encode kernel's gate cleared, and puts the gate back.
// It is how a test runs the reference: an encoder of its own, called only inside f.
func chimpEncodeWithoutKernel(f func()) {
	on := chimpEncodeKernelOn
	chimpEncodeKernelOn = false
	defer func() { chimpEncodeKernelOn = on }()
	f()
}

// chimpEncodeClearGate clears the encode kernel's gate until tb ends.
func chimpEncodeClearGate(tb testing.TB) {
	tb.Helper()
	on := chimpEncodeKernelOn
	chimpEncodeKernelOn = false
	tb.Cleanup(func() { chimpEncodeKernelOn = on })
}

// chimpEncodeCheckRequired fails tb when MEBO_REQUIRE_CHIMP_ENCODE_KERNEL is set
// and the process did not start with the encode kernel.
// Set the variable on a runner meant to execute the kernel: the kernel tests then fail where they would skip.
func chimpEncodeCheckRequired(tb testing.TB) {
	tb.Helper()
	if os.Getenv("MEBO_REQUIRE_CHIMP_ENCODE_KERNEL") != "" && !chimpEncodeKernelAtStart {
		tb.Fatalf("MEBO_REQUIRE_CHIMP_ENCODE_KERNEL is set, and the process started without the Chimp encode kernel (BMI2 %v)",
			arch.X86HasBMI2())
	}
}

// chimpEncodeRequireKernel skips tb unless the process started with the encode kernel,
// which a test that calls the assembly needs: it would fault on a CPU without BMI1 and BMI2.
// MEBO_REQUIRE_CHIMP_ENCODE_KERNEL turns the skip into a failure (chimpEncodeCheckRequired).
func chimpEncodeRequireKernel(tb testing.TB) {
	tb.Helper()
	chimpEncodeCheckRequired(tb)
	if !chimpEncodeKernelAtStart {
		tb.Skip("the CPU lacks BMI1 or BMI2, or GODEBUG masks one: no Chimp encode kernel")
	}
	require.True(tb, chimpEncodeKernelOn, "a test left the encode kernel's gate cleared")
}

// chimpEncodeBound returns the writable bytes the assembly needs at dst for n values.
func chimpEncodeBound(n int) int { return (7+69*(n-1))/8 + 16 }

// chimpEncodeCall calls the assembly on e for values, writing at dst, and returns the bytes it reports.
func chimpEncodeCall(e *NumericChimpEncoder, dst []byte, values []float64) int {
	return chimpEncodeAsm(e, &dst[0], &values[0], len(values), &chimpEncodeTable[0])
}

// chimpEncodeKernelStateOf returns the four fields of e the assembly reads and writes.
func chimpEncodeKernelStateOf(e *NumericChimpEncoder) chimpEncodeKernelState {
	return chimpEncodeKernelState{bitBuf: e.bitBuf, prevValue: e.prevValue, bitCount: e.bitCount, storedLeadingZeros: e.storedLeadingZeros}
}

// chimpEncodeFromState returns an encoder with an empty buffer in st.
func chimpEncodeFromState(st chimpEncodeKernelState, capacity int) *NumericChimpEncoder {
	return &NumericChimpEncoder{
		buf:                pool.NewByteBuffer(capacity),
		bitBuf:             st.bitBuf,
		prevValue:          st.prevValue,
		bitCount:           st.bitCount,
		storedLeadingZeros: st.storedLeadingZeros,
	}
}

// chimpEncodeReferenceBytes encodes values from st with writeValue, today's loop,
// and rewrites the result as the assembly leaves it from the same state:
// the bytes the loop committed, followed by the whole bytes of its accumulator, are the bytes expected at dst,
// and the accumulator's bits past them, moved to bit 63, and their count are the pending bits expected.
// It also returns the size of each value's record in bits.
// It never calls Bytes, which pads.
func chimpEncodeReferenceBytes(st chimpEncodeKernelState, values []float64) ([]byte, chimpEncodeKernelState, []int) {
	ref := chimpEncodeFromState(st, 16*len(values)+16)
	records := make([]int, len(values))
	for i, v := range values {
		before := len(ref.buf.B)*8 + ref.bitCount
		ref.writeValue(math.Float64bits(v))
		records[i] = len(ref.buf.B)*8 + ref.bitCount - before
	}
	whole := ref.bitCount / 8
	want := slices.Clone(ref.buf.B)
	for i := range whole {
		want = append(want, byte(ref.bitBuf>>(56-8*i)))
	}
	ws := chimpEncodeKernelState{
		bitBuf:             ref.bitBuf << (8 * whole),
		prevValue:          ref.prevValue,
		bitCount:           ref.bitCount & 7,
		storedLeadingZeros: ref.storedLeadingZeros,
	}

	return want, ws, records
}

// chimpEncodeXOR returns an XOR whose leading and trailing zero counts are lz and tz (lz + tz < 64),
// its bits between them drawn from rng.
func chimpEncodeXOR(rng *rand.Rand, lz, tz int) uint64 {
	top, bottom := 63-lz, tz
	mask := (^uint64(0) >> uint(lz)) & (^uint64(0) << uint(tz))

	return rng.Uint64()&mask | 1<<uint(top) | 1<<uint(bottom)
}

// chimpEncodeFormXOR returns an XOR that writeValue encodes in form ("00", "01", "10" or "11") after stored,
// with trailing zeros at the edge of the threshold (6 for flags 10 and 11, 7 for flag 01) when edge is set.
// It returns false for flag 10 after 65, which no XOR reaches.
func chimpEncodeFormXOR(rng *rand.Rand, form string, stored int, edge bool) (uint64, bool) {
	switch form {
	case "00":
		return 0, true
	case "01":
		lz := rng.Intn(57)
		tz := 7
		if !edge {
			tz = 7 + rng.Intn(64-lz-7)
		}

		return chimpEncodeXOR(rng, lz, tz), true
	}
	var lzs []int
	for lz := range 58 {
		if (chimpLeadingRound[lz] == stored) == (form == "10") {
			lzs = append(lzs, lz)
		}
	}
	if len(lzs) == 0 {
		return 0, false
	}
	lz := lzs[rng.Intn(len(lzs))]
	tz := 6
	if !edge {
		tz = rng.Intn(7)
	}

	return chimpEncodeXOR(rng, lz, tz), true
}

// chimpEncodePending returns n pending bits aligned to bit 63, drawn from rng, the bits below them zero.
// The first of them is set when n > 0, so the pending bits are never all zero.
func chimpEncodePending(rng *rand.Rand, n int) uint64 {
	if n == 0 {
		return 0
	}

	return (rng.Uint64() | 1<<63) &^ (^uint64(0) >> uint(n))
}

// chimpEncodeCorpus returns the columns the encode tests run, each a column of its own from its first value:
// every pair of leading and trailing zero counts of an XOR, the counts 6 and 7 among them for every bucket;
// zero XORs alone and in runs; signed zeros, infinities and NaNs with different payloads;
// the five shapes of BenchmarkChimpEncodeShapes; the alternating 69- and 61-bit and 68- and 69-bit columns;
// each stored leading count, 65 included, in front of each form;
// and lengths 1 to 100, then every 37th to 1,000, and 1,000.
func chimpEncodeCorpus() [][]float64 {
	rng := rand.New(rand.NewSource(0xc419))
	var cols [][]float64
	for _, n := range []int{1, 2, 3, 4, 5, 9, 30, 150} {
		for _, slot := range []int{0, 40, 60, 80} {
			cols = append(cols, generateChimpMixColumn(slot, n, int64(slot*1000+n)))
		}
	}
	lengths := make([]int, 0, 130)
	for n := 1; n <= 100; n++ {
		lengths = append(lengths, n)
	}
	for n := 137; n < 1000; n += 37 {
		lengths = append(lengths, n)
	}
	lengths = append(lengths, 1000)
	for i, n := range lengths {
		cols = append(cols, generateChimpMixColumn((i*7)%100, n, int64(i)))
	}

	// Every pair of leading and trailing zero counts, in two shapes each, in a random order,
	// with repeats (zero XORs) and returns to the previous value mixed in.
	var xors []uint64
	for lz := range 64 {
		for tz := 0; lz+tz < 64; tz++ {
			xors = append(xors, (^uint64(0)>>uint(lz))&(^uint64(0)<<uint(tz)), 1<<uint(63-lz)|1<<uint(tz))
		}
	}
	for round := range 3 {
		rng.Shuffle(len(xors), func(i, j int) { xors[i], xors[j] = xors[j], xors[i] })
		cur := rng.Uint64()
		col := make([]float64, 0, 2*len(xors)+1)
		col = append(col, math.Float64frombits(cur))
		for _, x := range xors {
			cur ^= x
			col = append(col, math.Float64frombits(cur))
			switch rng.Intn(4 + round) {
			case 0:
				col = append(col, math.Float64frombits(cur))
			case 1:
				cur ^= x
				col = append(col, math.Float64frombits(cur))
			default: // no extra value
			}
		}
		cols = append(cols, col)
	}

	// Each stored leading count in front of each form: a flag 11 value sets the count, a zero XOR sets 65.
	cur := rng.Uint64()
	front := []float64{math.Float64frombits(cur)}
	for _, stored := range chimpEncodeLeadingCounts {
		for _, form := range []string{"00", "01", "10", "11"} {
			for _, edge := range []bool{true, false} {
				x, ok := chimpEncodeFormXOR(rng, form, stored, edge)
				if !ok {
					continue
				}
				if stored == 65 {
					front = append(front, math.Float64frombits(cur))
				} else {
					cur ^= chimpEncodeXOR(rng, slices.Index(chimpLeadingRound[:], stored), rng.Intn(7))
					front = append(front, math.Float64frombits(cur))
				}
				cur ^= x
				front = append(front, math.Float64frombits(cur))
			}
		}
	}
	cols = append(cols, front)

	nan1, nan2 := math.Float64frombits(0x7ff8000000000001), math.Float64frombits(0xfff8000000000042)
	cols = append(cols,
		[]float64{0, 0, 0, 0, 0, 0},
		slices.Repeat([]float64{1.5}, 40),
		[]float64{1, 2, 1, 2, 1, 2, 1, 2, 1, 2},
		[]float64{math.Copysign(0, -1), 0, math.Inf(1), math.Inf(-1), nan1, nan2, nan1, nan1, math.MaxFloat64, math.SmallestNonzeroFloat64},
		chimpBucketSwitchValues(300),
		chimpMaxSpillValues(300),
	)

	return cols
}

// TestChimpEncode_Reserve requires chimpEncodeReserve to cover what the wrapper and the assembly touch past the buffer's length:
// the whole pending bytes in front of dst (up to 7), and the assembly's bound at dst.
func TestChimpEncode_Reserve(t *testing.T) {
	for n := 1; n <= 100_000; n++ {
		if need := 7 + chimpEncodeBound(n); chimpEncodeReserve(n) < need {
			t.Fatalf("chimpEncodeReserve(%d) = %d, need %d", n, chimpEncodeReserve(n), need)
		}
	}
}

// TestChimpEncode_Dispatch requires the encode kernel where the CPU has BMI1 and BMI2, and only there.
// It also requires the calls of it that WriteSlice makes:
// none for a column of 1, 2 or 3 values, whose run after the first value is shorter than chimpEncodeMinValues,
// and one for a column of 4 or 200.
// With the gate cleared WriteSlice never calls it.
// With MEBO_REQUIRE_CHIMP_ENCODE_KERNEL set it fails, and does not skip, when the process started without the kernel.
func TestChimpEncode_Dispatch(t *testing.T) {
	chimpEncodeCheckRequired(t)
	require.Equal(t, arch.X86HasBMI2(), chimpEncodeKernelAtStart, "the gate the process started with")
	require.Equal(t, chimpEncodeKernelAtStart, chimpEncodeKernelOn, "the gate now: a test left it cleared")
	t.Logf("chimp encode kernel at start: %v", chimpEncodeKernelAtStart)

	calls := func(n int) int {
		e := NewNumericChimpEncoder()
		defer e.Finish()
		e.WriteSlice(generateChimpMixColumn(80, n, int64(n)))

		return e.kernelCalls
	}
	counts := []int{1, 2, 3, 4, 200}
	if chimpEncodeKernelAtStart {
		for i, want := range []int{0, 0, 0, 1, 1} {
			require.Equal(t, want, calls(counts[i]), "kernel calls after a WriteSlice of %d values", counts[i])
		}
	}
	chimpEncodeClearGate(t)
	for _, n := range counts {
		require.Zero(t, calls(n), "kernel calls after a WriteSlice of %d values with the gate cleared", n)
	}
}

// TestChimpEncode_GODEBUG runs child processes with GODEBUG=cpu.bmi2=off and with cpu.bmi1=off,
// and requires each to start with the encode kernel's gate false.
// A child gets the GODEBUG of its row and nothing of the parent's, and no MEBO_REQUIRE_CHIMP_ENCODE_KERNEL.
func TestChimpEncode_GODEBUG(t *testing.T) {
	if os.Getenv("MEBO_CHIMP_ENCODE_CHILD") != "" {
		require.False(t, arch.X86HasBMI2(), "arch.X86HasBMI2 under GODEBUG=%s", os.Getenv("GODEBUG"))
		require.False(t, chimpEncodeKernelAtStart, "the encode kernel's gate under GODEBUG=%s", os.Getenv("GODEBUG"))

		return
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GODEBUG=") || strings.HasPrefix(kv, "MEBO_REQUIRE_CHIMP_ENCODE_KERNEL=")
	})
	for _, godebug := range []string{"cpu.bmi2=off", "cpu.bmi1=off"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestChimpEncode_GODEBUG$", "-test.count=1")
		cmd.Env = append(slices.Clone(env), "MEBO_CHIMP_ENCODE_CHILD=1", "GODEBUG="+godebug)
		out, err := cmd.CombinedOutput()
		require.NoErrorf(t, err, "child process with GODEBUG=%s:\n%s", godebug, out)
	}
}

// TestChimpEncode_Kernel calls the assembly directly and requires, against the reference in bytes
// (chimpEncodeReferenceBytes), the bytes at dst, the count it returns and the four fields it writes.
// One value at a time first: each pending bit count 0 to 7, crossed with each stored leading count and each form,
// with the trailing zeros at the threshold's edge and away from it.
// Then fixed cases: records that end below one byte, one of 61 bits on no pending bits (7 bytes and 5 bits),
// totals of 64 and 72 bits in one step, and a call of two records that reaches 80 bits.
// Then runs of 2 to 40 values from every such state.
func TestChimpEncode_Kernel(t *testing.T) {
	chimpEncodeRequireKernel(t)
	rng := rand.New(rand.NewSource(0xc41a))
	var single, runs []chimpEncodeKernelCase
	for pending := range 8 {
		for _, stored := range chimpEncodeLeadingCounts {
			for _, form := range []string{"00", "01", "10", "11"} {
				for _, edge := range []bool{true, false} {
					x, ok := chimpEncodeFormXOR(rng, form, stored, edge)
					if !ok {
						continue
					}
					prev := rng.Uint64()
					st := chimpEncodeKernelState{bitBuf: chimpEncodePending(rng, pending), prevValue: prev, bitCount: pending, storedLeadingZeros: stored}
					name := fmt.Sprintf("pending %d, stored %d, flag %s, edge %v", pending, stored, form, edge)
					single = append(single, chimpEncodeKernelCase{name: name, state: st, values: []float64{math.Float64frombits(prev ^ x)}})
					run := []float64{math.Float64frombits(prev ^ x)}
					for cur, length := prev^x, 2+rng.Intn(39); len(run) < length; {
						f := []string{"00", "01", "10", "11"}[rng.Intn(4)]
						y, _ := chimpEncodeFormXOR(rng, f, chimpLeadingRound[rng.Intn(64)], rng.Intn(2) == 0)
						cur ^= y
						run = append(run, math.Float64frombits(cur))
					}
					runs = append(runs, chimpEncodeKernelCase{name: name + ", run", state: st, values: run})
				}
			}
		}
	}

	// fixed returns a case from pending bits and XORs, and checks the record sizes it is meant to have.
	fixed := func(name string, pending, stored int, records []int, xors ...uint64) chimpEncodeKernelCase {
		prev := rng.Uint64()
		c := chimpEncodeKernelCase{name: name, state: chimpEncodeKernelState{
			bitBuf: chimpEncodePending(rng, pending), prevValue: prev, bitCount: pending, storedLeadingZeros: stored,
		}}
		for _, x := range xors {
			prev ^= x
			c.values = append(c.values, math.Float64frombits(prev))
		}
		_, _, got := chimpEncodeReferenceBytes(c.state, c.values)
		require.Equal(t, records, got, "%s: record sizes", name)

		return c
	}
	lead8 := chimpEncodeXOR(rng, 8, 0)
	lead0 := chimpEncodeXOR(rng, 0, 0)
	single = append(single,
		fixed("two bits on none", 0, 65, []int{2}, 0),
		fixed("two bits on five", 5, 24, []int{2}, 0),
		fixed("61 bits on none: 7 bytes and 5 bits", 0, 65, []int{61}, lead8),
		fixed("64 bits in one step", 3, 0, []int{61}, lead8),
		fixed("64 bits in one step, flag 01", 0, 65, []int{64}, chimpEncodeXOR(rng, 0, 11)),
		fixed("72 bits in one step, flag 11", 3, 65, []int{69}, lead0),
		fixed("72 bits in one step, flag 10", 6, 0, []int{66}, lead0),
		fixed("76 bits in one step", 7, 8, []int{69}, lead0),
	)
	runs = append(runs,
		fixed("80 bits in two records", 0, 65, []int{68, 12}, chimpEncodeXOR(rng, 0, 7), 1<<39),
		fixed("80 bits in two records after pending bits", 2, 0, []int{66, 12}, lead0, 1<<39),
	)

	for _, c := range append(single, runs...) {
		n := len(c.values)
		want, ws, _ := chimpEncodeReferenceBytes(c.state, c.values)
		e := &NumericChimpEncoder{bitBuf: c.state.bitBuf, prevValue: c.state.prevValue, bitCount: c.state.bitCount, storedLeadingZeros: c.state.storedLeadingZeros}
		dst := bytes.Repeat([]byte{0xFF}, chimpEncodeBound(n))
		got := chimpEncodeCall(e, dst, c.values)
		require.Equal(t, len(want), got, "%s: bytes returned", c.name)
		require.Equal(t, want, dst[:got], "%s: bytes at dst", c.name)
		require.Equal(t, ws, chimpEncodeKernelStateOf(e), "%s: state", c.name)
	}
}

// TestChimpEncode_WrapperCapacity calls chimpEncodeKernel on an encoder whose buffer has no spare capacity,
// for each incoming bit count 0 to 63 with pending bits that are not zero, for buffer lengths of every residue modulo 8,
// and for runs that make the assembly return no byte and every residue of bytes modulo 8.
// The bytes in front must be untouched, and the whole state must equal the reference's after the same values.
func TestChimpEncode_WrapperCapacity(t *testing.T) {
	chimpEncodeRequireKernel(t)
	rng := rand.New(rand.NewSource(0xc41b))
	var runs [][]float64
	for n := 1; n <= 36; n++ {
		runs = append(runs, slices.Repeat([]float64{2.5}, n)) // zero XORs after a previous value of 2.5
	}
	for n := 1; n <= 12; n++ {
		runs = append(runs, generateChimpMixColumn(80+n, n, int64(n)))
	}
	for bitCount := range 64 {
		for residue := range 8 {
			returned := map[int]bool{}
			for _, run := range runs {
				front := make([]byte, 8*rng.Intn(3)+residue)
				_, _ = rng.Read(front)
				st := chimpEncodeState{
					buf:    front,
					bitBuf: chimpEncodePending(rng, bitCount), prevValue: math.Float64bits(2.5),
					bitCount: bitCount, count: 1 + rng.Intn(100), storedLeadingZeros: chimpEncodeLeadingCounts[rng.Intn(9)],
				}
				got := chimpEncodeWithState(st)
				ref := chimpEncodeWithState(st)
				ref.buf.Grow(16 * len(run))
				for _, v := range run {
					ref.writeValue(math.Float64bits(v))
				}
				_, _, records := chimpEncodeReferenceBytes(chimpEncodeKernelState{
					prevValue: st.prevValue, bitCount: bitCount & 7, storedLeadingZeros: st.storedLeadingZeros,
				}, run)
				w := bitCount & 7
				for _, r := range records {
					w += r
				}
				returned[w/8] = true

				got.chimpEncodeKernel(run)
				name := fmt.Sprintf("bit count %d, length %d, run of %d", bitCount, len(front), len(run))
				require.Equal(t, front, got.buf.B[:len(front)], "%s: bytes in front", name)
				require.Equal(t, chimpEncodeStateOf(ref), chimpEncodeStateOf(got), "%s: state", name)
			}
			// Every record is 2 bits or more, so only 5 or fewer pending bits can leave the assembly returning no byte.
			if bitCount&7 <= 5 {
				require.True(t, returned[0], "bit count %d: no run returns no byte", bitCount)
			}
			for r := range 8 {
				found := false
				for w := range returned {
					found = found || w > 0 && w%8 == r
				}
				require.True(t, found, "bit count %d: no run returns a count of bytes with residue %d", bitCount, r)
			}
		}
	}
}

// chimpEncodeWithState returns an encoder in st, its buffer a copy of st.buf with no spare capacity.
func chimpEncodeWithState(st chimpEncodeState) *NumericChimpEncoder {
	return &NumericChimpEncoder{
		buf:                &pool.ByteBuffer{B: slices.Clip(slices.Clone(st.buf))},
		bitBuf:             st.bitBuf,
		prevValue:          st.prevValue,
		bitCount:           st.bitCount,
		count:              st.count,
		storedLeadingZeros: st.storedLeadingZeros,
		firstValue:         st.firstValue,
	}
}

// TestChimpEncode_State cuts each column of the corpus at random points into slices, writes them with WriteSlice,
// and after every call requires the whole state to equal the reference's,
// which writes the same slices with the gate cleared.
// At a column's end Size is read before Bytes; a fifth of the columns end with Reset and no Bytes,
// and the next column follows in the same buffer.
// A column's first value and five zero XORs, in one call, is a fixed case:
// the assembly writes one byte, which the wrapper must take back into the accumulator.
// A column encoded while the package's variables are initialised must leave the reference's state too.
func TestChimpEncode_State(t *testing.T) {
	chimpEncodeCheckRequired(t)
	rng := rand.New(rand.NewSource(0xc41c))
	ref, got := NewNumericChimpEncoder(), NewNumericChimpEncoder()
	t.Cleanup(ref.Finish)
	t.Cleanup(got.Finish)
	calls := got.kernelCalls
	check := func(where string) {
		t.Helper()
		require.Equal(t, chimpEncodeStateOf(ref), chimpEncodeStateOf(got), where)
	}

	var atInit chimpEncodeState
	chimpEncodeWithoutKernel(func() { atInit = chimpEncodeStateAfter(generateChimpMixColumn(80, 4, 1)) })
	require.Equal(t, atInit, chimpEncodeAtInit, "a column encoded while the package's variables are initialised")

	got.WriteSlice([]float64{7, 7, 7, 7, 7, 7})
	chimpEncodeWithoutKernel(func() { ref.WriteSlice([]float64{7, 7, 7, 7, 7, 7}) })
	check("a first value and five zero XORs")
	require.Equal(t, 8, got.Size(), "Size after a first value and five zero XORs")
	got.Reset()
	chimpEncodeWithoutKernel(ref.Reset)

	for ci, col := range chimpEncodeCorpus() {
		for off := 0; off < len(col); {
			n := 1 + rng.Intn(min(len(col)-off, 70))
			chunk := col[off : off+n]
			off += n
			got.WriteSlice(chunk)
			chimpEncodeWithoutKernel(func() { ref.WriteSlice(chunk) })
			check(fmt.Sprintf("column %d, after the values to %d", ci, off))
		}
		var refSize int
		chimpEncodeWithoutKernel(func() { refSize = ref.Size() })
		require.Equal(t, refSize, got.Size(), "column %d: Size before Bytes", ci)
		require.Equal(t, ref.Len(), got.Len(), "column %d: Len", ci)
		if rng.Intn(5) > 0 {
			var refBytes []byte
			chimpEncodeWithoutKernel(func() { refBytes = slices.Clone(ref.Bytes()) })
			require.Equal(t, refBytes, got.Bytes(), "column %d: Bytes", ci)
			check(fmt.Sprintf("column %d, after Bytes", ci))
		}
		got.Reset()
		chimpEncodeWithoutKernel(ref.Reset)
		check(fmt.Sprintf("column %d, after Reset", ci))
	}
	if chimpEncodeKernelAtStart {
		require.Greater(t, got.kernelCalls, calls, "the encode kernel never ran")
	}
}

// TestChimpEncode_FirstValue requires a column's first value to be written as its 64 raw bits:
// for signed zeros, the infinities and two NaN payloads, through Write and through WriteSlice,
// on a new encoder, after Bytes and Reset, and after Reset alone.
// Read from the fields straight after the call: the buffer grew by those 8 bytes, firstValue is false,
// and the whole state equals the reference's.
func TestChimpEncode_FirstValue(t *testing.T) {
	chimpEncodeCheckRequired(t)
	specials := []float64{
		0, math.Copysign(0, -1), math.Inf(1), math.Inf(-1),
		math.Float64frombits(0x7ff8000000000001), math.Float64frombits(0xfff0000000c0ffee),
	}
	before := map[string]func(e *NumericChimpEncoder){
		"a new encoder":   func(*NumericChimpEncoder) {},
		"Bytes and Reset": func(e *NumericChimpEncoder) { e.WriteSlice([]float64{1, 2, 3, 4, 5}); e.Bytes(); e.Reset() },
		"Reset alone":     func(e *NumericChimpEncoder) { e.WriteSlice([]float64{1, 2, 3, 4, 5}); e.Reset() },
	}
	write := map[string]func(e *NumericChimpEncoder, v float64){
		"Write":      func(e *NumericChimpEncoder, v float64) { e.Write(v) },
		"WriteSlice": func(e *NumericChimpEncoder, v float64) { e.WriteSlice([]float64{v}) },
	}
	for _, v := range specials {
		for bname, prepare := range before {
			for wname, w := range write {
				name := fmt.Sprintf("%x through %s after %s", math.Float64bits(v), wname, bname)
				ref, got := NewNumericChimpEncoder(), NewNumericChimpEncoder()
				chimpEncodeWithoutKernel(func() { prepare(ref); w(ref, v) })
				prepare(got)
				start := len(got.buf.B)
				w(got, v)
				require.Len(t, got.buf.B, start+8, "%s: the buffer grows by 8 bytes", name)
				require.Equal(t, math.Float64bits(v), binary.BigEndian.Uint64(got.buf.B[start:]), "%s: raw bits", name)
				require.False(t, got.firstValue, name)
				require.Equal(t, chimpEncodeStateOf(ref), chimpEncodeStateOf(got), name)
				ref.Finish()
				got.Finish()
			}
		}
	}
}

// chimpEncodeFuzzValues turns in into values: a kind byte, then for a kind that needs them the bytes of an XOR or a value.
// Kinds give the previous value again (a zero XOR), the previous value with a short XOR, and eight raw bytes.
func chimpEncodeFuzzValues(in []byte, prev uint64, limit int) ([]float64, []byte, uint64) {
	var values []float64
	for len(in) > 0 && len(values) < limit {
		kind := in[0]
		in = in[1:]
		switch kind % 3 {
		case 1:
			if len(in) < 2 {
				return values, nil, prev
			}
			prev ^= uint64(in[0]) << (in[1] % 64)
			in = in[2:]
		case 2:
			if len(in) < 8 {
				return values, nil, prev
			}
			prev = binary.LittleEndian.Uint64(in)
			in = in[8:]
		default: // the previous value again
		}
		values = append(values, math.Float64frombits(prev))
	}

	return values, in, prev
}

// FuzzChimpEncodeKernel turns bytes into a sequence of calls of WriteSlice, Len, Size, Bytes and Reset,
// with the values and the split points taken from the bytes,
// and after every call requires the call's result where it has one, Len and the whole state to equal the reference's:
// an encoder that makes the same calls with the gate cleared.
func FuzzChimpEncodeKernel(f *testing.F) {
	rng := rand.New(rand.NewSource(0xc41d))
	for _, col := range [][]float64{
		generateChimpMixColumn(0, 30, 1), generateChimpMixColumn(80, 40, 2), chimpMaxSpillValues(20), chimpBucketSwitchValues(20),
	} {
		seed := make([]byte, 0, 16*len(col))
		for off := 0; off < len(col); {
			n := min(1+rng.Intn(12), len(col)-off)
			seed = append(seed, byte(5*(n-1)))
			for _, v := range col[off : off+n] {
				seed = binary.LittleEndian.AppendUint64(append(seed, 2), math.Float64bits(v))
			}
			off += n
			seed = append(seed, byte(rng.Intn(5)))
		}
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		ref, got := NewNumericChimpEncoder(), NewNumericChimpEncoder()
		defer ref.Finish()
		defer got.Finish()
		var prev uint64
		for step := 0; len(in) > 0; step++ {
			op := in[0]
			in = in[1:]
			var want, have any
			switch op % 5 {
			case 0:
				var values []float64
				values, in, prev = chimpEncodeFuzzValues(in, prev, 1+int(op/5)%40)
				got.WriteSlice(values)
				chimpEncodeWithoutKernel(func() { ref.WriteSlice(values) })
			case 1:
				want, have = ref.Len(), got.Len()
			case 2:
				chimpEncodeWithoutKernel(func() { want = ref.Size() })
				have = got.Size()
			case 3:
				chimpEncodeWithoutKernel(func() { want = slices.Clone(ref.Bytes()) })
				have = slices.Clone(got.Bytes())
			default:
				got.Reset()
				chimpEncodeWithoutKernel(ref.Reset)
			}
			require.Equal(t, want, have, "step %d, call %d: result", step, op%5)
			require.Equal(t, ref.Len(), got.Len(), "step %d, call %d: Len", step, op%5)
			require.Equal(t, chimpEncodeStateOf(ref), chimpEncodeStateOf(got), "step %d, call %d: state", step, op%5)
		}
	})
}
