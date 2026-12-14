//go:build !amd64

package chimp

import "testing"

// chimpEncodeClearGate does nothing off amd64, where the encode kernel's gate is a false constant.
func chimpEncodeClearGate(testing.TB) {}

// chimpEncodeWithoutKernel runs f; off amd64 there is no encode kernel to turn off.
func chimpEncodeWithoutKernel(f func()) { f() }
