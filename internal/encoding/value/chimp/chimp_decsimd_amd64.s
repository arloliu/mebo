#include "textflag.h"
#include "go_asm.h"

// Byte order reversal of every qword, as a VPSHUFB control: the stream is big-endian.
DATA chimpGroupBswap<>+0(SB)/8, $0x0001020304050607
DATA chimpGroupBswap<>+8(SB)/8, $0x08090A0B0C0D0E0F
DATA chimpGroupBswap<>+16(SB)/8, $0x0001020304050607
DATA chimpGroupBswap<>+24(SB)/8, $0x08090A0B0C0D0E0F
DATA chimpGroupBswap<>+32(SB)/8, $0x0001020304050607
DATA chimpGroupBswap<>+40(SB)/8, $0x08090A0B0C0D0E0F
DATA chimpGroupBswap<>+48(SB)/8, $0x0001020304050607
DATA chimpGroupBswap<>+56(SB)/8, $0x08090A0B0C0D0E0F
GLOBL chimpGroupBswap<>(SB), RODATA|NOPTR, $64

// func chimpGroupDecodeAVX512Asm(st *chimpGroupState, steps int, out *uint64) int
//
// Decodes up to `steps` values from each of eight Chimp columns at once, one column per 64-bit lane,
// and returns the number of steps it completed. Row r of out receives the eight values of step r.
// The columns may sit in eight different buffers: every lane has its own base pointer in st,
// and its bit position and end are counted from that base.
//
// One step, for all lanes: load the 64-bit window at the lane's bit position
// (two gathered qwords at base + pos>>3, shifted by pos&7, so 16 bytes are read per lane),
// take the 2-bit flag, the 3-bit leading bucket and the 6-bit significant-bit count from its top,
// pick the header and payload widths by flag, XOR the payload into the previous value, store the row,
// advance the position and update the stored leading count.
//
//   flag 00  value unchanged                      header 2,  payload 0
//   flag 01  bucket, count, payload, zero tail    header 11, payload count (0 meaning 64)
//   flag 10  payload under the stored leading     header 2,  payload 64 - stored
//   flag 11  bucket, payload                      header 5,  payload 64 - leading
//
// The loop leaves before committing a step that any lane cannot take:
// a header and payload wider than the 64-bit window, a flag 10 with no stored leading,
// a negative count of trailing zeros, or a next position past the lane's end.
// It does not decide what such a value is; the caller's scalar loop does.
// On return st.pos, st.prev and st.stored hold the state after the completed steps,
// which is the state of NumericChimpDecoder.DecodeAll's loop after the same number of values.
// st.base and st.end are not written.
//
// Memory safety. The gathers have no base register: their indices are the lanes' absolute addresses.
// Those addresses exist only in Z31 (the bases) and Z4 (base + byte offset) while this function runs,
// and nothing derived from one is written to st, to out, or returned.
// The collector sees the eight pointers in st.base, which the caller keeps reachable, and never moves heap objects.
// This function is a NOSPLIT leaf without a CALL and without a frame, so it has no stack-growth check,
// and the runtime does not preempt assembly asynchronously
// (isAsyncSafePoint in runtime/preempt.go, read for Go 1.25 and Go 1.26; read it again for any later release).
// So no safe point occurs between loading the bases and the last gather, and no stack can move meanwhile.
// The caller keeps 16 readable bytes of the lane's own buffer after every column's end.
//
// Needs AVX-512 F, BW (VPSHUFB on 512 bits) and DQ (VPMOVQ2M).
//
// Register map:
//   BX  = st                 DI = out row pointer (advanced 64 per step)
//   CX  = steps left         DX = steps asked     SI = 0, the gathers' base register
//   Z0  = pos (bits from the lane's base)         Z1 = prev      Z2 = stored leading
//   Z3  = end (bits)         Z31 = base addresses
//   Z4  = address of the lane's current byte      Z5 = bit offset inside that byte
//   Z6  = window, then the payload                Z7/Z8 = window scratch
//   Z9  = flag               Z10 = leading of the bucket         Z11 = 6-bit count
//   Z12 = header width       Z13 = 64 - leading   Z14 = payload width   Z15 = 64 - stored
//   Z27 = trailing zeros     Z28 = header + payload              Z29 = next position   Z30 = scratch
//   Z16 = 7   Z17 = 64   Z18 = byte reversal   Z19 = leading table   Z20 = header width table
//   Z21 = 0xFF   Z22 = 0x38   Z23 = 63   Z24 = 1   Z25 = 65   Z26 = 2
//   K3  = flags 01 and 11    K4 = flags 10 and 11   K5 = flag 01   K6/K7 = reasons to leave
TEXT ·chimpGroupDecodeAVX512Asm(SB), NOSPLIT, $0-32
	MOVQ st+0(FP), BX
	MOVQ steps+8(FP), CX
	MOVQ out+16(FP), DI
	MOVQ CX, DX
	XORQ SI, SI

	VMOVDQU64 chimpGroupState_base(BX), Z31
	VMOVDQU64 chimpGroupState_pos(BX), Z0
	VMOVDQU64 chimpGroupState_end(BX), Z3
	VMOVDQU64 chimpGroupState_prev(BX), Z1
	VMOVDQU64 chimpGroupState_stored(BX), Z2

	MOVQ         $7, AX
	VPBROADCASTQ AX, Z16
	MOVQ         $64, AX
	VPBROADCASTQ AX, Z17
	VMOVDQU64    chimpGroupBswap<>(SB), Z18
	MOVQ         $0x18161412100C0800, AX // leading zeros of buckets 0..7, one per byte
	VPBROADCASTQ AX, Z19
	MOVQ         $0x05020B02, AX         // header widths of flags 0..3, one per byte
	VPBROADCASTQ AX, Z20
	MOVQ         $0xFF, AX
	VPBROADCASTQ AX, Z21
	MOVQ         $0x38, AX
	VPBROADCASTQ AX, Z22
	MOVQ         $63, AX
	VPBROADCASTQ AX, Z23
	MOVQ         $1, AX
	VPBROADCASTQ AX, Z24
	MOVQ         $65, AX
	VPBROADCASTQ AX, Z25
	MOVQ         $2, AX
	VPBROADCASTQ AX, Z26

	TESTQ CX, CX
	JEQ   done

loop:
	// 64-bit window of every lane at its bit position.
	VPSRLQ     $3, Z0, Z4
	VPADDQ     Z31, Z4, Z4                // address of the lane's current byte
	VPANDQ     Z16, Z0, Z5                // bit offset inside the byte
	KXNORW     K1, K1, K1
	VPGATHERQQ (SI)(Z4*1), K1, Z6         // SI is zero
	KXNORW     K2, K2, K2
	VPGATHERQQ 8(SI)(Z4*1), K2, Z7
	VPSHUFB    Z18, Z6, Z6
	VPSHUFB    Z18, Z7, Z7
	VPSLLVQ    Z5, Z6, Z6
	VPSUBQ     Z5, Z17, Z8
	VPSRLVQ    Z8, Z7, Z7                 // a count of 64 gives 0
	VPORQ      Z7, Z6, Z6                 // the window

	// Header fields.
	VPSRLQ   $62, Z6, Z9                  // flag
	VPSRLQ   $56, Z6, Z10
	VPANDQ   Z22, Z10, Z10                // bucket * 8
	VPSRLVQ  Z10, Z19, Z10
	VPANDQ   Z21, Z10, Z10                // leading of the bucket
	VPSRLQ   $53, Z6, Z11
	VPSUBQ   Z24, Z11, Z11
	VPANDQ   Z23, Z11, Z11
	VPADDQ   Z24, Z11, Z11                // 6-bit count, 0 meaning 64
	VPSLLQ   $3, Z9, Z12
	VPSRLVQ  Z12, Z20, Z12
	VPANDQ   Z21, Z12, Z12                // header width
	VPTESTMQ Z24, Z9, K3                  // flags 01 and 11
	VPTESTMQ Z26, Z9, K4                  // flags 10 and 11

	// Payload width, by flag: 0, the 6-bit count, 64 - stored, 64 - leading.
	VPSUBQ      Z10, Z17, Z13             // 64 - leading
	VPBLENDMQ   Z13, Z11, K4, Z14
	VPSUBQ      Z2, Z17, Z15              // 64 - stored
	VMOVDQA64.Z Z15, K4, Z15
	VPBLENDMQ   Z14, Z15, K3, Z14         // payload width

	// Trailing zeros, flag 01 only.
	VPSUBQ      Z11, Z13, Z27
	KANDNW      K3, K4, K5
	VMOVDQA64.Z Z27, K5, Z27

	VPADDQ Z12, Z14, Z28                  // header + payload
	VPADDQ Z28, Z0, Z29                   // next position

	// Leave before committing a step any lane cannot take.
	VPCMPUQ  $6, Z17, Z28, K6             // wider than the window
	VPCMPUQ  $6, Z17, Z14, K7             // flag 10 with no stored leading
	KORW     K6, K7, K6
	VPMOVQ2M Z27, K7                      // negative trailing count
	KORW     K6, K7, K6
	VPCMPUQ  $6, Z3, Z29, K7              // past the lane's end
	KORW     K6, K7, K6
	KORTESTW K6, K6
	JNZ      done

	VPSLLVQ   Z12, Z6, Z6
	VPSUBQ    Z14, Z17, Z30
	VPSRLVQ   Z30, Z6, Z6                 // a count of 64 gives 0: the unchanged flag
	VPSLLVQ   Z27, Z6, Z6
	VPXORQ    Z6, Z1, Z1
	VMOVDQU64 Z1, (DI)
	ADDQ      $64, DI

	VMOVDQA64 Z10, K3, Z2                 // flag 11 takes the bucket's leading
	VPBLENDMQ Z2, Z25, K4, Z2             // flags 00 and 01 drop it
	VMOVDQA64 Z29, Z0

	DECQ CX
	JNZ  loop

done:
	VMOVDQU64 Z0, chimpGroupState_pos(BX)
	VMOVDQU64 Z1, chimpGroupState_prev(BX)
	VMOVDQU64 Z2, chimpGroupState_stored(BX)
	SUBQ      CX, DX
	VZEROUPPER
	MOVQ DX, ret+24(FP)
	RET

// The constants of the AVX2 kernel, 32 bytes each, which it reads as memory operands.
// CHIMP_QWORDS4 defines one that holds a value in each of its four qwords.
#define CHIMP_QWORDS4(name, v) \
	DATA name<>+0(SB)/8, $v \
	DATA name<>+8(SB)/8, $v \
	DATA name<>+16(SB)/8, $v \
	DATA name<>+24(SB)/8, $v \
	GLOBL name<>(SB), RODATA|NOPTR, $32

CHIMP_QWORDS4(chimpGroupY7, 7)
CHIMP_QWORDS4(chimpGroupY38, 0x38)
CHIMP_QWORDS4(chimpGroupYFF, 0xFF)
CHIMP_QWORDS4(chimpGroupY1, 1)
CHIMP_QWORDS4(chimpGroupY63, 63)
CHIMP_QWORDS4(chimpGroupY64, 64)
CHIMP_QWORDS4(chimpGroupY65, 65)
CHIMP_QWORDS4(chimpGroupYLeading, 0x18161412100C0800) // leading zeros of buckets 0..7, one per byte
CHIMP_QWORDS4(chimpGroupYHeader, 0x05020B02)          // header widths of flags 0..3, one per byte

// Byte order reversal of every qword, as chimpGroupBswap has it for 64 bytes.
DATA chimpGroupYBswap<>+0(SB)/8, $0x0001020304050607
DATA chimpGroupYBswap<>+8(SB)/8, $0x08090A0B0C0D0E0F
DATA chimpGroupYBswap<>+16(SB)/8, $0x0001020304050607
DATA chimpGroupYBswap<>+24(SB)/8, $0x08090A0B0C0D0E0F
GLOBL chimpGroupYBswap<>(SB), RODATA|NOPTR, $32

// CHIMP_AVX2_WINDOW loads the 16 bytes at each lane's current byte, for the four lanes of one half:
// POS holds their bit positions and OFF is the half's offset into the fields of the state, 0 or 32.
// The four byte addresses go to R8 to R11, and a 16-byte load through each brings the lane's bytes in.
// It leaves the lanes' first qwords in Y10 and their second qwords in Y11.
#define CHIMP_AVX2_WINDOW(POS, OFF) \
	VPSRLQ       $3, POS, Y8 \
	VPADDQ       chimpGroupState_base+OFF(BX), Y8, Y8 \
	VMOVQ        X8, R8 \
	VPEXTRQ      $1, X8, R9 \
	VEXTRACTI128 $1, Y8, X9 \
	VMOVQ        X9, R10 \
	VPEXTRQ      $1, X9, R11 \
	VMOVDQU      (R8), X10 \
	VMOVDQU      (R9), X11 \
	VINSERTI128  $1, (R10), Y10, Y10 \
	VINSERTI128  $1, (R11), Y11, Y11 \
	VPUNPCKHQDQ  Y11, Y10, Y9 \
	VPUNPCKLQDQ  Y11, Y10, Y10 \
	VMOVDQA      Y9, Y11

// CHIMP_AVX2_STEP takes one value from each of the four lanes of one half, from what CHIMP_AVX2_WINDOW left.
// POS, PREV and STORED are the half's positions, previous values and stored leading counts, and OFF is as above.
// It XORs the payloads into PREV and leaves the next positions in Y12, the next stored leading counts in Y11,
// and in MSK a bit for every lane that cannot take the step.
// There is no variable blend: every select is AND, ANDN and OR on full-qword masks, of which a lane sets at most one.
#define CHIMP_AVX2_STEP(POS, PREV, STORED, OFF, MSK) \
	VPSHUFB   chimpGroupYBswap<>(SB), Y10, Y10 \
	VPSHUFB   chimpGroupYBswap<>(SB), Y11, Y11 \
	VPAND     chimpGroupY7<>(SB), POS, Y8 \
	VPSLLVQ   Y8, Y10, Y10 \
	VPSUBQ    Y8, Y15, Y8 \
	VPSRLVQ   Y8, Y11, Y11 \ // a count of 64 gives 0
	VPOR      Y11, Y10, Y10 \ // the window
	VPSRAD    $31, Y10, Y12 \
	VPSHUFD   $0xF5, Y12, Y12 \ // flags 10 and 11
	VPSLLQ    $1, Y10, Y13 \
	VPSRAD    $31, Y13, Y13 \
	VPSHUFD   $0xF5, Y13, Y13 \ // flags 01 and 11
	VPAND     Y13, Y12, Y14 \ // flag 11
	VPANDN    Y13, Y12, Y13 \ // flag 01
	VPANDN    chimpGroupY65<>(SB), Y12, Y11 \ // 65 under flags 00 and 01
	VPANDN    Y12, Y14, Y12 \ // flag 10
	VPAND     STORED, Y12, Y8 \
	VPOR      Y8, Y11, Y11 \ // next stored leading but for flag 11
	VPSUBQ    STORED, Y15, Y8 \
	VPAND     Y8, Y12, Y12 \ // payload width of flag 10: 64 - stored
	VPSRLQ    $56, Y10, Y8 \
	VPAND     chimpGroupY38<>(SB), Y8, Y8 \ // bucket * 8
	VMOVDQU   chimpGroupYLeading<>(SB), Y9 \
	VPSRLVQ   Y8, Y9, Y8 \
	VPAND     chimpGroupYFF<>(SB), Y8, Y8 \ // leading of the bucket
	VPAND     Y14, Y8, Y9 \
	VPOR      Y9, Y11, Y11 \ // next stored leading
	VPSUBQ    Y8, Y15, Y8 \ // 64 - leading
	VPSRLQ    $53, Y10, Y9 \
	VPSUBQ    chimpGroupY1<>(SB), Y9, Y9 \
	VPAND     chimpGroupY63<>(SB), Y9, Y9 \
	VPADDQ    chimpGroupY1<>(SB), Y9, Y9 \ // 6-bit count, 0 meaning 64
	VPAND     Y8, Y14, Y14 \ // payload width of flag 11
	VPSUBQ    Y9, Y8, Y8 \
	VPAND     Y13, Y8, Y8 \ // trailing zeros, flag 01 only
	VPAND     Y13, Y9, Y9 \ // payload width of flag 01
	VPOR      Y12, Y9, Y9 \
	VPOR      Y14, Y9, Y9 \ // payload width
	VPSRLQ    $62, Y10, Y12 \
	VPSLLQ    $3, Y12, Y12 \
	VMOVDQU   chimpGroupYHeader<>(SB), Y13 \
	VPSRLVQ   Y12, Y13, Y12 \
	VPAND     chimpGroupYFF<>(SB), Y12, Y12 \ // header width
	VPSLLVQ   Y12, Y10, Y13 \
	VPADDQ    Y9, Y12, Y12 \ // header + payload
	VPSUBQ    Y9, Y15, Y9 \ // 64 - payload width
	VPSRLVQ   Y9, Y13, Y13 \ // a count of 64 gives 0: the unchanged flag
	VPSLLVQ   Y8, Y13, Y13 \
	VPXOR     Y13, PREV, PREV \
	VPCMPGTQ  Y15, Y9, Y13 \ // payload width below 0: flag 10 with no stored leading
	VPCMPGTQ  Y15, Y12, Y9 \ // wider than the window
	VPOR      Y9, Y13, Y13 \
	VPOR      Y8, Y13, Y13 \ // negative trailing count
	VPADDQ    Y12, POS, Y12 \ // next position
	VPCMPGTQ  chimpGroupState_end+OFF(BX), Y12, Y9 \ // past the lane's end
	VPOR      Y9, Y13, Y13 \
	VMOVMSKPD Y13, MSK

// func chimpGroupDecodeAVX2Asm(st *chimpGroupState, steps int, out *uint64) int
//
// The kernel of chimpGroupDecodeAVX512Asm for a CPU with AVX2:
// the same arguments, the same result, and the same state and rows on return.
// The eight lanes are two halves of four, lanes 0 to 3 and lanes 4 to 7, each a chain of its own in YMM registers.
// A step computes the first half, then the second, and commits both or neither.
//
// One step of a half: the lanes' byte addresses, base + pos>>3, go to four general registers,
// four 16-byte loads bring the bytes in, and two unpacks split them into the lanes' first and second qwords,
// which are reversed and shifted by pos&7 into the 64-bit window.
// The window's two top bits become three full-qword masks, m01, m10 and m11, one for each flag that carries a payload;
// a lane of flag 00 has all three clear.
// Every select is an AND with a mask and an OR of the parts:
//
//   payload width        (count & m01) | ((64 - stored) & m10) | ((64 - leading) & m11)
//   next stored leading  (65 &^ (m10 | m11)) | (stored & m10) | (leading & m11)
//   trailing zeros       (64 - leading - count) & m01
//
// It uses no variable blend and no gather, which run from microcode on some cores that have AVX2 and no AVX-512.
//
// The loop leaves before committing a step that any lane cannot take, on the conditions of the AVX-512 kernel.
// Each condition is a sign bit, and VMOVMSKPD collects the sign bits of a half's four lanes:
// 64 - payload width above 64 (a flag 10 with no stored leading has a width of 64 - 65),
// header + payload above 64, a negative count of trailing zeros, and a next position past the lane's end.
// A half XORs its payloads into prev before that test, and its row is stored after it,
// so on the way out prev is loaded again from the last completed row, or st.prev is left unwritten when there is none.
// The next positions and stored leading counts of the first half wait in Y6 and Y7 until both halves have passed.
//
// The caller's preconditions: 0 <= steps <= 64 and out holds steps rows;
// for every lane pos <= end and end < 1<<62; stored is 0, 8, 12, 16, 18, 20, 22, 24, or 65 for none;
// and 16 bytes are readable at base + end>>3.
// Under them every quantity compared is a small signed number (64 - payload width is 0 to 65,
// header + payload 1 to 75, and a next position at most end + 75),
// so the signed VPCMPGTQ agrees with the unsigned comparisons of the AVX-512 kernel.
// A lane that meets no condition has its next position at or below its end, which keeps pos <= end.
// Three variable shifts can get a count of 64 or more, for which VPSRLVQ and VPSLLVQ give zero:
// the second qword by 64 - (pos&7) at a byte-aligned position, which is the zero wanted;
// the payload right by 64 - payload width, 64 for flag 00, whose XOR value is zero, and 65 on a step that is rejected;
// and the payload left by a negative count of trailing zeros, on a step that is rejected.
//
// Memory it touches:
//
//   the lanes' payloads   read, 16 bytes at base + pos>>3 once per lane and step: never past base + end>>3 + 16
//   st.pos, st.stored     read on entry, written on return
//   st.prev               read on entry, written on return when a step completed
//   st.base, st.end       read every step, never written
//   the constants         read
//   out                   rows 0 to completed-1 written; row completed-1 read on return when a step completed
//
// With steps zero it reads the state, writes pos and stored back unchanged, and touches no payload and no row.
//
// Memory safety. The lanes' absolute addresses exist only in Y8, in X9 and in R8 to R11 while this function runs.
// R8 to R11 still hold the last step's addresses on return, as dead registers,
// and nothing derived from an address is written to st, to out, or returned:
// the stores write positions, values and stored leading counts.
// st.base is read from memory every step and never written, and the row read on return is one this call wrote.
// The collector sees the eight pointers in st.base, which the caller keeps reachable, and never moves heap objects.
// This function is a NOSPLIT leaf without a CALL and without a frame, so it has no stack-growth check,
// and the runtime does not preempt assembly asynchronously
// (isAsyncSafePoint in runtime/preempt.go, read for Go 1.25 and Go 1.26; read it again for any later release).
// So no safe point occurs between loading an address and the last load through it, and no stack can move meanwhile.
// The caller keeps 16 readable bytes of the lane's own buffer after every column's end.
//
// Needs AVX2 and nothing else: no BMI instruction, and no instruction, register or encoding of AVX-512.
//
// Register map:
//   BX  = st                 DI = out row pointer (advanced 64 per step)
//   CX  = steps left         DX = steps asked
//   R8..R11 = byte addresses of a half's four lanes    AX, R12 = the halves' reasons to leave
//   Y0, Y1 = pos of lanes 0..3 and 4..7 (bits from the lane's base)
//   Y2, Y3 = prev            Y4, Y5 = stored leading
//   Y6, Y7 = next pos and next stored leading of lanes 0..3, until the step commits
//   Y8..Y14 = scratch; after a half's step Y12 = next pos, Y11 = next stored leading
//   Y15 = 64, kept across the steps: the wrapper this function is called through restores Go's zero register
TEXT ·chimpGroupDecodeAVX2Asm(SB), NOSPLIT, $0-32
	MOVQ    st+0(FP), BX
	MOVQ    steps+8(FP), CX
	MOVQ    out+16(FP), DI
	MOVQ    CX, DX
	VMOVDQU chimpGroupState_pos(BX), Y0
	VMOVDQU chimpGroupState_pos+32(BX), Y1
	VMOVDQU chimpGroupState_prev(BX), Y2
	VMOVDQU chimpGroupState_prev+32(BX), Y3
	VMOVDQU chimpGroupState_stored(BX), Y4
	VMOVDQU chimpGroupState_stored+32(BX), Y5
	VMOVDQU chimpGroupY64<>(SB), Y15
	TESTQ   CX, CX
	JEQ     done

loop:
	CHIMP_AVX2_WINDOW(Y0, 0)
	CHIMP_AVX2_STEP(Y0, Y2, Y4, 0, AX)
	VMOVDQA Y12, Y6
	VMOVDQA Y11, Y7
	CHIMP_AVX2_WINDOW(Y1, 32)
	CHIMP_AVX2_STEP(Y1, Y3, Y5, 32, R12)

	// Leave before committing a step any lane cannot take.
	ORL     R12, AX
	JNZ     done
	VMOVDQA Y6, Y0
	VMOVDQA Y12, Y1
	VMOVDQA Y7, Y4
	VMOVDQA Y11, Y5
	VMOVDQU Y2, (DI)
	VMOVDQU Y3, 32(DI)
	ADDQ    $64, DI
	DECQ    CX
	JNZ     loop

done:
	// prev holds the XOR of a step that did not complete: take it from the last completed row, if there is one.
	CMPQ    CX, DX
	JEQ     noprev
	VMOVDQU -64(DI), Y2
	VMOVDQU -32(DI), Y3
	VMOVDQU Y2, chimpGroupState_prev(BX)
	VMOVDQU Y3, chimpGroupState_prev+32(BX)

noprev:
	VMOVDQU Y0, chimpGroupState_pos(BX)
	VMOVDQU Y1, chimpGroupState_pos+32(BX)
	VMOVDQU Y4, chimpGroupState_stored(BX)
	VMOVDQU Y5, chimpGroupState_stored+32(BX)
	SUBQ    CX, DX
	VZEROUPPER
	MOVQ    DX, ret+24(FP)
	RET
