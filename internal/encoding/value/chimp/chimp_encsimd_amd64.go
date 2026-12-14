//go:build amd64

package chimp

import (
	"encoding/binary"

	"github.com/arloliu/mebo/internal/arch"
)

var (
	// chimpEncodeKernelOn enables the encode kernel where the CPU supports BMI1 and BMI2.
	// GODEBUG=cpu.bmi2=off (or cpu.bmi1=off) turns it off for a process.
	chimpEncodeKernelOn = arch.X86HasBMI2()

	// chimpEncodeTable holds three words per position of an XOR's highest set bit:
	// the rounded leading count, the header of flag 11, and the header of flag 01 without its count,
	// both headers aligned to bit 63.
	// It is built from chimpLeadingRound and chimpLeadingRepresentation, the arrays writeValue reads,
	// so the kernel and writeValue cannot disagree about a bucket.
	// It is a variable's initializer and not an init function:
	// a package-level variable that encodes values is then initialised after it, not before.
	chimpEncodeTable = chimpEncodeBuildTable()
)

// chimpEncodeBuildTable returns the contents of chimpEncodeTable.
func chimpEncodeBuildTable() (table [64 * 3]uint64) {
	for bit := range 64 {
		lz := 63 - bit
		rep := chimpLeadingRepresentation[lz]
		table[bit*3] = uint64(chimpLeadingRound[lz]) //nolint:gosec // a leading count, 0 to 24
		table[bit*3+1] = 0xC000000000000000 | rep<<59
		table[bit*3+2] = 0x4000000000000000 | rep<<59
	}

	return table
}

// chimpEncodeAsm encodes n values (n >= 1), none of them a column's first, as writeValue does one at a time.
// It reads and writes e.bitBuf, e.bitCount, e.prevValue and e.storedLeadingZeros, and returns the bytes written at dst.
// It needs e.bitCount below 8, and leaves it there; the assembly lists its other preconditions.
// dst must have (7 + 69*(n-1))/8 + 16 writable bytes.
//
//go:noescape
func chimpEncodeAsm(e *NumericChimpEncoder, dst *byte, src *float64, n int, tab *uint64) int

// chimpEncodeReserve returns the bytes chimpEncodeKernel reserves past the buffer's length for n values.
// The wrapper and the kernel touch at most 7 + (7 + 69*(n-1))/8 + 16 bytes past it.
func chimpEncodeReserve(n int) int { return 10*n + 40 }

// chimpEncodeKernel encodes values, none of them the column's first, with the assembly kernel,
// and leaves the encoder as writeValue would have left it after the same values.
// Its caller counts them.
func (e *NumericChimpEncoder) chimpEncodeKernel(values []float64) {
	e.buf.Grow(chimpEncodeReserve(len(values)))
	b := e.buf.B
	nb := len(b)
	b = b[:cap(b)]

	// The kernel wants fewer than 8 pending bits: write the whole pending bytes out.
	full := e.bitCount >> 3
	if full != 0 {
		binary.BigEndian.PutUint64(b[nb:], e.bitBuf)
		nb += full
		e.bitBuf <<= uint(full * 8)
		e.bitCount &= 7
	}

	e.kernelCalls++
	nb += chimpEncodeAsm(e, &b[nb], &values[0], len(values), &chimpEncodeTable[0])

	// writeValue commits whole 8-byte words: take the bytes past the last word boundary back into the accumulator.
	// The 8-byte load stays inside the reservation; what it reads past nb is masked off.
	if k := uint(nb-len(e.buf.B)) & 7; k != 0 {
		nb -= int(k)
		e.bitBuf = binary.BigEndian.Uint64(b[nb:])&^(^uint64(0)>>(k*8)) | e.bitBuf>>(k*8)
		e.bitCount += int(k * 8)
	}
	e.buf.B = e.buf.B[:nb] // the length alone: storing b[:nb] would store the pointer too, with a write barrier
}
