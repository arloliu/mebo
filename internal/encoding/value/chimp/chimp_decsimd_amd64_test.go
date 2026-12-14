//go:build linux || darwin

package chimp

import (
	"cmp"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// chimpGroupGuardedPayloads maps eight readable pages, each followed by a PROT_NONE page,
// so a payload that ends at its page's end has no readable byte after it.
func chimpGroupGuardedPayloads(t *testing.T) (pages [8][]byte) {
	t.Helper()
	page := syscall.Getpagesize()
	mem, err := syscall.Mmap(-1, 0, 16*page, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := syscall.Munmap(mem); err != nil {
			t.Errorf("munmap: %v", err)
		}
	})
	for i := range pages {
		require.NoError(t, syscall.Mprotect(mem[(2*i+1)*page:(2*i+2)*page], syscall.PROT_NONE))
		// The slice's capacity runs on into the guard page, as a payload's capacity may run past its length.
		pages[i] = mem[2*i*page : (2*i+1)*page]
	}

	return pages
}

// chimpGuardedTail maps enough readable pages for size bytes, followed by a PROT_NONE page,
// and returns the last size bytes before that page: nothing after the slice's end can be read or written.
func chimpGuardedTail(t *testing.T, size int) []byte {
	t.Helper()
	page := syscall.Getpagesize()
	readable := (size + page - 1) / page * page
	mem, err := syscall.Mmap(-1, 0, readable+page, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := syscall.Munmap(mem); err != nil {
			t.Errorf("munmap: %v", err)
		}
	})
	require.NoError(t, syscall.Mprotect(mem[readable:], syscall.PROT_NONE))

	return mem[readable-size : readable : readable]
}

// TestChimpEncode_StoreFootprint calls the encode assembly with dst poisoned with 0xFF and ending at a PROT_NONE page,
// and its values ending at another.
// The page is placed where the furthest store ends: the largest, over the column's records,
// of the record's write position plus 16 for a non-zero XOR or 8 for a zero one,
// from the reference's record sizes and the pending bits on entry.
// Columns: zero XORs only; one non-zero value; a short record followed by a zero XOR,
// whose first store ends at 16 and its last at 9; and the alternating columns of 69 and 61 bits and of 68 and 69;
// with 0 and 7 pending bits, and of 1, 2, 63, 64 and 1,000 values.
// The bytes written must equal the reference's in bytes, so a store that was dropped leaves its poison showing.
func TestChimpEncode_StoreFootprint(t *testing.T) {
	chimpEncodeRequireKernel(t)
	type column struct {
		name   string
		prev   uint64
		values []float64
	}
	negZero := math.Copysign(0, -1) // 0x8000000000000000: after a previous value of zero, a 12-bit record
	columns := []column{{name: "short record then a zero XOR", values: []float64{negZero, negZero}}}
	for _, n := range []int{1, 2, 63, 64, 1000} {
		bucket, spill := chimpBucketSwitchValues(n+1), chimpMaxSpillValues(n+1)
		columns = append(columns,
			column{fmt.Sprintf("zero XORs, %d", n), math.Float64bits(2.5), slices.Repeat([]float64{2.5}, n)},
			column{fmt.Sprintf("69 and 61 bits, %d", n), math.Float64bits(bucket[0]), bucket[1:]},
			column{fmt.Sprintf("68 and 69 bits, %d", n), math.Float64bits(spill[0]), spill[1:]},
		)
	}
	rng := rand.New(rand.NewSource(0xc41e))
	for _, c := range columns {
		for _, pending := range []int{0, 7} {
			st := chimpEncodeKernelState{bitBuf: chimpEncodePending(rng, pending), prevValue: c.prev, bitCount: pending, storedLeadingZeros: 65}
			want, ws, records := chimpEncodeReferenceBytes(st, c.values)
			furthest, pos, prev := 0, pending, st.prevValue
			for i, bits := range records {
				store := 16
				if math.Float64bits(c.values[i]) == prev {
					store = 8
				}
				furthest = max(furthest, pos/8+store)
				pos += bits
				prev = math.Float64bits(c.values[i])
			}
			require.LessOrEqual(t, furthest, chimpEncodeBound(len(c.values)), "%s: the bound", c.name)
			if c.name == columns[0].name && pending == 0 {
				require.Equal(t, []int{12, 2}, records, "%s: record sizes", c.name)
				require.Equal(t, 16, furthest, "%s: the furthest store", c.name)
			}

			dst := chimpGuardedTail(t, furthest)
			for i := range dst {
				dst[i] = 0xFF
			}
			srcBytes := chimpGuardedTail(t, 8*len(c.values))
			src := unsafe.Slice((*float64)(unsafe.Pointer(&srcBytes[0])), len(c.values))
			copy(src, c.values)

			e := &NumericChimpEncoder{bitBuf: st.bitBuf, prevValue: st.prevValue, bitCount: st.bitCount, storedLeadingZeros: st.storedLeadingZeros}
			got := chimpEncodeCall(e, dst, src)
			name := fmt.Sprintf("%s, %d pending bits", c.name, pending)
			require.Equal(t, len(want), got, "%s: bytes returned", name)
			require.Equal(t, want, dst[:got], "%s: bytes at dst", name)
			require.Equal(t, ws, chimpEncodeKernelStateOf(e), "%s: state", name)
		}
	}
}

// TestChimpGroup_GuardPage ends every lane's payload immediately before a PROT_NONE page.
// Lanes with 0, 7, 8 and 15 bytes of payload after the column must not enter the kernel, the lanes with exactly 16 must,
// and nothing may fault or differ from DecodeAll.
// Every lane asks for more values than its column holds, so the kernel walks the shortest lane to its last bit;
// each lane takes its turn as the shortest, with a column whose values end on its last bit,
// where the kernel's window load starts at the first byte after the column and needs all 16 bytes.
//
// In a second set of groups all eight lanes enter the kernel.
// The shortest lane has exactly 16 bytes between its column and the inaccessible page, and every other lane 64,
// so each of the eight lanes in turn is the one whose load must not pass 16 bytes.
func TestChimpGroup_GuardPage(t *testing.T) { chimpGroupEachKernel(t, testChimpGroupGuardPage) }

// testChimpGroupGuardPage is TestChimpGroup_GuardPage with the group decode on one kernel.
func testChimpGroupGuardPage(t *testing.T) {
	chimpGroupRequireKernel(t)
	pages := chimpGroupGuardedPayloads(t)
	chimpGroupGuardPageGroups(t, pages, func(_, lane int) int { return [8]int{16, 0, 16, 7, 16, 8, 16, 15}[lane] })
	chimpGroupGuardPageGroups(t, pages, func(shortest, lane int) int {
		if lane == shortest {
			return chimpGroupReadAhead
		}

		return 4 * chimpGroupReadAhead
	})
}

// chimpGroupGuardPageGroups decodes eight groups on the guarded pages, each lane in turn the shortest of its group,
// and compares every lane with DecodeAll.
// tail gives the bytes of payload between a lane's column and the page's end, by the group's shortest lane and the lane.
// The lanes with chimpGroupReadAhead bytes or more enter the kernel, in one call that stops where the first of them ends.
func chimpGroupGuardPageGroups(t *testing.T, pages [8][]byte, tail func(shortest, lane int) int) {
	t.Helper()
	const short, long, extra = 30, 38, 8

	// endsOnLastBit returns a dense column of n values that DecodeAll, asked for more, walks to its very last bit.
	endsOnLastBit := func(lane, n int) []byte {
		for seed := int64(1); ; seed++ {
			column := chimpGroupEncode(generateChimpMixColumn(chimpGroupDenseSlot+lane, n, seed))
			trace := chimpGroupTrace(column, math.MaxInt32)
			if chimpGroupWide(column, math.MaxInt32) == 0 && trace[len(trace)-1].bitPos == len(column)*8 {
				return column
			}
		}
	}

	rng := rand.New(rand.NewSource(53))
	for shortest := range 8 {
		var g ColumnGroup
		var want [8][]float64
		var produced [8]int
		kernelSteps, kernelLanes := math.MaxInt, 0
		for i := range 8 {
			n := long
			if i == shortest {
				n = short
			}
			column := endsOnLastBit(i, n)
			payload := pages[i][len(pages[i])-len(column)-tail(shortest, i):]
			_, _ = rng.Read(payload)
			copy(payload, column)

			g.Payload[i], g.Off[i], g.Len[i], g.Count[i] = payload, 0, len(column), n+extra
			g.Dst[i] = make([]float64, n+extra+1)
			chimpGroupFill(g.Dst[i])
			want[i] = make([]float64, n+extra+1)
			chimpGroupFill(want[i])
			produced[i] = NumericChimpDecoder{}.DecodeAll(column, n+extra, want[i])
			require.GreaterOrEqual(t, produced[i], n)
			require.Less(t, produced[i], n+extra, "lane %d: the column holds what it is asked for", i)
			if tail(shortest, i) >= chimpGroupReadAhead {
				kernelSteps = min(kernelSteps, produced[i]-1)
				kernelLanes++
			}
		}

		g.Decode(8)
		for i := range 8 {
			require.Equal(t, produced[i], g.Produced[i], "shortest %d: lane %d", shortest, i)
			require.True(t, chimpGroupSameBits(want[i], g.Dst[i]), "shortest %d: lane %d differs from DecodeAll", shortest, i)
		}
		// Only the lanes with 16 bytes or more enter, and the kernel stops where the first of them ends.
		require.Equal(t, kernelLanes, g.Columns, "shortest %d: columns in the kernel", shortest)
		require.Equal(t, kernelSteps, g.Steps, "shortest %d: kernel steps", shortest)
		require.Equal(t, 1, g.Calls, "shortest %d: kernel calls", shortest)
	}
}

// TestChimpGroup_GODEBUG runs child processes, one with no CPU feature masked off and the others with some,
// and requires the kernel each of them dispatches to:
//
//	GODEBUG                         a CPU with AVX-512 and AVX2   a CPU with AVX2 only
//	no cpu. option                  avx2                          avx2
//	cpu.avx512dq=off                avx2                          avx2
//	cpu.avx512bw=off                avx2                          avx2
//	cpu.avx2=off                    avx512                        none
//	cpu.avx2=off,cpu.avx512dq=off   none                          none
//
// The parent picks its column from the kernels it sees, so it must see the whole CPU:
// it skips when its own GODEBUG masks a CPU feature, and when MEBO_REQUIRE_CHIMP_KERNEL is set,
// which is how the commands that require a kernel are run.
// A child gets the GODEBUG of its row and nothing of the parent's, and no MEBO_REQUIRE_CHIMP_KERNEL.
func TestChimpGroup_GODEBUG(t *testing.T) {
	if want := os.Getenv("MEBO_CHIMP_GROUP_CHILD"); want != "" {
		require.Equal(t, want, cmp.Or(GroupKernel(), "none"), "the group decode kernel under GODEBUG=%s", os.Getenv("GODEBUG"))

		return
	}
	if os.Getenv("MEBO_REQUIRE_CHIMP_KERNEL") != "" || strings.Contains(os.Getenv("GODEBUG"), "cpu.") {
		t.Skip("the process may not see the whole CPU: GODEBUG masks a feature, or MEBO_REQUIRE_CHIMP_KERNEL is set")
	}
	var column int
	switch {
	case slices.Equal(chimpGroupKernelsAtStart, []string{"avx2", "avx512"}):
		column = 0
	case slices.Equal(chimpGroupKernelsAtStart, []string{"avx2"}):
		column = 1
	default:
		t.Skip("the CPU has no Chimp group decode kernel")
	}
	rows := []struct {
		godebug string
		want    [2]string
	}{
		{"", [2]string{"avx2", "avx2"}},
		{"cpu.avx512dq=off", [2]string{"avx2", "avx2"}},
		{"cpu.avx512bw=off", [2]string{"avx2", "avx2"}},
		{"cpu.avx2=off", [2]string{"avx512", "none"}},
		{"cpu.avx2=off,cpu.avx512dq=off", [2]string{"none", "none"}},
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GODEBUG=") || strings.HasPrefix(kv, "MEBO_REQUIRE_CHIMP_KERNEL=")
	})
	for _, row := range rows {
		cmd := exec.Command(os.Args[0], "-test.run=^TestChimpGroup_GODEBUG$", "-test.count=1")
		cmd.Env = append(slices.Clone(env), "MEBO_CHIMP_GROUP_CHILD="+row.want[column], "GODEBUG="+row.godebug)
		out, err := cmd.CombinedOutput()
		require.NoErrorf(t, err, "child process with GODEBUG=%s, which must dispatch to %s:\n%s", row.godebug, row.want[column], out)
	}
}
