//go:build !amd64

package chimp

// chimpEncodeKernelOn is false off amd64, where the encode kernel has no implementation:
// the compiler removes what it guards.
const chimpEncodeKernelOn = false

// chimpEncodeKernel has no implementation off amd64, where chimpEncodeKernelOn is false and nothing calls it.
func (*NumericChimpEncoder) chimpEncodeKernel([]float64) {
	panic("chimp: the encode kernel has no implementation on this architecture")
}
