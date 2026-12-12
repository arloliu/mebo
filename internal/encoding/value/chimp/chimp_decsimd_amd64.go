//go:build amd64

package chimp

// chimpGroupDecodeAVX512Asm is the AVX-512 kernel behind ColumnGroup.Decode (needs AVX-512 F, BW and DQ).
// It runs only where the AVX2 kernel is off.
// It takes up to steps values from each of the eight lanes of st, writes one row of eight values per step to out,
// which must hold steps rows, and returns the number of steps it completed;
// st.pos, st.prev and st.stored then hold the state after those steps.
// It stops before a step that any lane cannot take, and reads 16 bytes at any byte offset up to a lane's end.
// It reads through the pointers in st.base, which is all the collector needs to see:
// the assembly says why no address it derives from them can go stale.
//
//go:noescape
func chimpGroupDecodeAVX512Asm(st *chimpGroupState, steps int, out *uint64) int

// chimpGroupDecodeAVX2Asm is the AVX2 kernel behind ColumnGroup.Decode, the one a CPU with AVX2 runs (needs AVX2 only).
// Its arguments, its result and the state and rows it leaves are those of chimpGroupDecodeAVX512Asm,
// for a caller that keeps steps at or below 64 and every lane's pos at or below its end; the assembly lists the rest.
// It reads 16 bytes at any byte offset up to a lane's end, through the pointers in st.base.
//
//go:noescape
func chimpGroupDecodeAVX2Asm(st *chimpGroupState, steps int, out *uint64) int

// chimpGroupKernel runs the group decode kernel GroupKernel names.
// With both gates false it completes no step, as the stub off amd64 does,
// so no caller can reach an instruction the CPU lacks, whatever it checked first.
// It tests the gates and calls each kernel directly:
// through a function variable the state would escape, and the caller's ColumnGroup would move to the heap.
func chimpGroupKernel(st *chimpGroupState, steps int, out *uint64) int {
	switch {
	case chimpGroupAVX2:
		return chimpGroupDecodeAVX2Asm(st, steps, out)
	case chimpGroupAVX512:
		return chimpGroupDecodeAVX512Asm(st, steps, out)
	}

	return 0
}
