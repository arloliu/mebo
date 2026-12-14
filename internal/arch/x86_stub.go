//go:build !amd64

package arch

// X86HasAVX2 reports whether the current x86 CPU supports AVX2 instructions.
// Always returns false on non-amd64 platforms.
func X86HasAVX2() bool {
	return false
}

// X86HasAVX512 reports whether the current x86 CPU supports AVX-512 instructions.
// Always returns false on non-amd64 platforms.
func X86HasAVX512() bool {
	return false
}

// X86HasAVX512DQ reports whether the current x86 CPU supports the AVX-512
// Foundation plus the Doubleword-and-Quadword extension. Always returns false
// on non-amd64 platforms.
func X86HasAVX512DQ() bool {
	return false
}

// X86HasAVX512BW reports whether the current x86 CPU supports the AVX-512 Foundation plus the Byte-and-Word extension.
// Always returns false on non-amd64 platforms.
func X86HasAVX512BW() bool {
	return false
}

// X86HasPOPCNT reports whether the current x86 CPU supports the POPCNT instruction.
// Always returns false on non-amd64 platforms.
func X86HasPOPCNT() bool {
	return false
}

// X86HasAVX512VBMI reports whether the current x86 CPU supports the AVX-512
// baseline plus the VBMI extension. Always returns false on non-amd64 platforms.
func X86HasAVX512VBMI() bool {
	return false
}

// X86HasBMI2 reports whether the current x86 CPU supports the BMI1 and BMI2 instructions.
// Always returns false on non-amd64 platforms.
func X86HasBMI2() bool {
	return false
}
