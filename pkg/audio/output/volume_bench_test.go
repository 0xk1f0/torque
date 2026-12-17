// ABOUTME: Benchmarks for the per-chunk volume/mute path (Malgo.Write's
// ABOUTME: per-sample hot loop). A 48kHz/16-bit stereo 20ms chunk is 3840
// ABOUTME: int32 samples; at 50 chunks/s that is ~192k samples/s of work.
package output

import "testing"

func benchSamples(n int) []int32 {
	s := make([]int32, n)
	for i := range s {
		// In the 24-bit range, as decoder output always is.
		s[i] = int32((i*99991)%(2*8388607) - 8388607)
	}
	return s
}

// BenchmarkApplyVolumeScratchVol100 measures the default volume-100 path with
// in-range samples — the steady-state config — where the pre-optimization code
// still multiplied every sample by a 1.0 float multiplier.
func BenchmarkApplyVolumeScratchVol100(b *testing.B) {
	samples := benchSamples(3840)
	var scratch []int32
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		out := applyVolumeScratch(samples, 100, false, &scratch)
		if len(out) != len(samples) {
			b.Fatal("bad length")
		}
	}
}

func BenchmarkApplyVolumeScratchVol50(b *testing.B) {
	samples := benchSamples(3840)
	var scratch []int32
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		out := applyVolumeScratch(samples, 50, false, &scratch)
		if len(out) != len(samples) {
			b.Fatal("bad length")
		}
	}
}

func BenchmarkApplyVolumeScratchMuted(b *testing.B) {
	samples := benchSamples(3840)
	var scratch []int32
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		out := applyVolumeScratch(samples, 80, true, &scratch)
		if len(out) != len(samples) {
			b.Fatal("bad length")
		}
	}
}
