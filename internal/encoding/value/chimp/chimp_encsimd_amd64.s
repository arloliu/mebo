#include "textflag.h"
#include "go_asm.h"

// The headers and counts the conditional moves take from memory: CMOV has no immediate operand.
DATA chimpEncH10<>+0(SB)/8, $0x8000000000000000
GLOBL chimpEncH10<>(SB), RODATA|NOPTR, $8
DATA chimpEncC2<>+0(SB)/8, $2
GLOBL chimpEncC2<>(SB), RODATA|NOPTR, $8
DATA chimpEncC11<>+0(SB)/8, $11
GLOBL chimpEncC11<>(SB), RODATA|NOPTR, $8
DATA chimpEncC65<>+0(SB)/8, $65
GLOBL chimpEncC65<>(SB), RODATA|NOPTR, $8

// func chimpEncodeAsm(e *NumericChimpEncoder, dst *byte, src *float64, n int, tab *uint64) int
//
// Encodes the n values at src (n >= 1), none of them a column's first,
// as NumericChimpEncoder.writeValue does one at a time,
// and returns the number of whole bytes written at dst.
// It reads e.bitBuf, e.bitCount, e.prevValue and e.storedLeadingZeros on entry and writes them on exit;
// on exit e.bitCount is below 8 and e.bitBuf holds those bits aligned to bit 63, the bits below them zero.
//
// Preconditions, which chimpEncodeKernel meets:
//   - n >= 1, and src holds n values;
//   - e.bitCount < 8, and the bits of e.bitBuf below the pending ones are zero;
//   - e.storedLeadingZeros is 0, 8, 12, 16, 18, 20, 22, 24, or 65 for none;
//   - dst has (7 + 69*(n-1))/8 + 16 writable bytes, in integer division;
//   - tab is &chimpEncodeTable[0].
//
// One value:
//   1. XOR with the previous value: e.prevValue for the first, the source word before it for the others.
//   2. A zero XOR branches: two zero bits are added, the stored leading count becomes 65,
//      and the pending bits are stored as one word.
//      This is the only branch on the data.
//   3. Otherwise BSR gives the XOR's highest set bit, which indexes three words of the table:
//      the rounded leading count, the header of flag 11, and the header of flag 01 without its count,
//      both headers aligned to bit 63.
//      TZCNT gives the trailing zeros.
//   4. Conditional moves choose the form:
//      flag 11 by default, flag 10 when the rounded leading count equals the stored one,
//      flag 01 when the trailing zeros exceed 6.
//      The same moves choose the header, its width (5, 2 or 11), the payload width and the next stored leading count.
//   5. The header and the payload, both aligned to bit 63, are shifted behind the pending bits;
//      the payload bits that do not fit in 64 go to a second word.
//   6. Both words are stored, 16 bytes, byte-swapped to big-endian.
//      The write position advances by the whole bytes among pending, header and payload bits,
//      at most 9 (7 pending and 69 of flag 11 are 76 bits), and the bits past them stay pending, fewer than 8.
//
// Memory reads and writes:
//   - src[0..n-1], read, each word twice (as the value and as the next value's previous one);
//   - tab, 64 entries of three words, and the four constants above, read;
//   - e.bitBuf, e.bitCount, e.storedLeadingZeros and e.prevValue, read on entry and written on exit;
//   - dst, written: 16 bytes per non-zero XOR and 8 per zero XOR, at the write position.
//     The write position before value k (from 0) is at most (7 + 69k)/8 bytes past dst,
//     so the last store ends at most (7 + 69*(n-1))/8 + 16 bytes past dst.
//
// Memory safety.
// This function is a NOSPLIT leaf without a CALL and without a frame ($0-48),
// so it has no stack-growth check and no safe point,
// and the runtime does not preempt assembly asynchronously
// (isAsyncSafePoint in runtime/preempt.go, read for Go 1.25 and Go 1.26; read it again for any later release).
// dst, src, e and tab are pointer arguments of a Go declaration, so the caller's frame keeps their objects alive;
// the write position is derived from dst and lives in DI only.
// Every store to dst is of non-pointer data into a byte array, and the four fields of e are integers,
// so no write barrier is owed.
// R14 and R15 are free in ABI0 assembly, and the references to this file's constants do not go through the GOT.
//
// Needs BMI1 (TZCNT) and BMI2 (SHLX, SHRX, RORX).
//
// Register map:
//   SI  = the source, advanced 8 per value        R15 = the source's end
//   DI  = the write position                      R12 = tab
//   R9  = the stored leading count                R10 = the pending bits, aligned to bit 63
//   R11 = the number of pending bits              BX  = the XOR, then the payload aligned to bit 63
//   R8  = the table index, then the flag 01 header without its count
//   R13 = the rounded leading count, then the payload width
//   R14 = the trailing zeros, then the flag 01 header
//   CX  = n on entry, then the header             AX  = the header width, then scratch
//   DX  = the significant bits of flag 01, then scratch
TEXT ·chimpEncodeAsm(SB), NOSPLIT, $0-48
	MOVQ e+0(FP), AX
	MOVQ dst+8(FP), DI
	MOVQ src+16(FP), SI
	MOVQ n+24(FP), CX
	MOVQ tab+32(FP), R12
	MOVQ NumericChimpEncoder_bitBuf(AX), R10
	MOVQ NumericChimpEncoder_bitCount(AX), R11
	MOVQ NumericChimpEncoder_storedLeadingZeros(AX), R9
	LEAQ (SI)(CX*8), R15
	MOVQ (SI), BX
	XORQ NumericChimpEncoder_prevValue(AX), BX
	JMP  body

loop:
	MOVQ (SI), BX
	XORQ -8(SI), BX

body:
	ADDQ    $8, SI
	TESTQ   BX, BX
	JEQ     zero
	BSRQ    BX, R8                    // the highest set bit: the table index
	TZCNTQ  BX, R14
	LEAQ    (R8)(R8*2), R8
	MOVQ    (R12)(R8*8), R13          // rounded leading count
	SHLXQ   R13, BX, BX               // payload, aligned to bit 63
	MOVQ    8(R12)(R8*8), CX          // header of flag 11
	MOVL    $5, AX
	CMPQ    R13, R9
	CMOVQEQ chimpEncH10<>(SB), CX     // flag 10
	CMOVQEQ chimpEncC2<>(SB), AX
	MOVQ    R13, R9                   // stored leading count after flags 10 and 11
	NEGQ    R13
	ADDQ    $64, R13                  // payload width of flags 10 and 11
	MOVQ    R13, DX
	SUBQ    R14, DX                   // significant bits of flag 01
	CMPQ    R14, $6
	RORXQ   $11, DX, R14              // the count at bits 58..53
	MOVQ    16(R12)(R8*8), R8
	LEAQ    (R8)(R14*1), R14          // header of flag 01
	CMOVQGT R14, CX
	CMOVQGT chimpEncC11<>(SB), AX
	CMOVQGT DX, R13
	CMOVQGT chimpEncC65<>(SB), R9

	SHRXQ   R11, CX, CX
	ORQ     CX, R10
	ADDQ    AX, R11                   // pending + header: at most 18
	SHRXQ   R11, BX, AX
	ORQ     AX, R10                   // the first 64 bits
	MOVQ    R11, DX
	NOTQ    DX
	ADDQ    BX, BX
	SHLXQ   DX, BX, BX                // the payload bits that did not fit
	MOVQ    R10, AX
	BSWAPQ  AX
	MOVQ    AX, (DI)                  // the first word
	MOVQ    BX, AX
	BSWAPQ  AX
	MOVQ    AX, 8(DI)                 // the second word
	ADDQ    R13, R11                  // pending + header + payload: at most 76
	MOVQ    R11, AX
	SHRQ    $3, AX
	ADDQ    AX, DI
	SHLQ    $3, AX                    // the bits written as whole bytes
	ANDQ    $7, R11                   // the bits left pending
	CMPQ    AX, $64
	CMOVQCC BX, R10                   // 64 or more went out: the second word holds what is pending
	SHLXQ   AX, R10, R10
	CMPQ    SI, R15
	JCS     loop
	JMP     done

zero:
	MOVQ    chimpEncC65<>(SB), R9
	ADDQ    $2, R11                   // two zero bits: at most 9 pending
	MOVQ    R10, AX
	BSWAPQ  AX
	MOVQ    AX, (DI)                  // the pending bits, as one word
	MOVQ    R11, AX
	SHRQ    $3, AX
	ADDQ    AX, DI
	SHLQ    $3, AX                    // the bits written as a whole byte, or none
	SHLXQ   AX, R10, R10
	ANDQ    $7, R11                   // the bits left pending, zero bits included
	CMPQ    SI, R15
	JCS     loop

done:
	MOVQ e+0(FP), AX
	MOVQ -8(SI), BX
	MOVQ BX, NumericChimpEncoder_prevValue(AX)
	MOVQ R10, NumericChimpEncoder_bitBuf(AX)
	MOVQ R11, NumericChimpEncoder_bitCount(AX)
	MOVQ R9, NumericChimpEncoder_storedLeadingZeros(AX)
	SUBQ dst+8(FP), DI
	MOVQ DI, ret+40(FP)
	RET
