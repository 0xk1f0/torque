// ABOUTME: Benchmarks for the clock-sync temporal mapping, which runs on the
// ABOUTME: audio hot path: Scheduler.Schedule calls
// ABOUTME: ClockSync.ServerToLocalTime once per chunk (25–50 times/s).
package sync

import "testing"

func benchClockSync() *ClockSync {
	return NewClockSyncWithConfig(DefaultTimeFilterConfig())
}

func BenchmarkServerToLocalTime(b *testing.B) {
	cs := benchClockSync()
	cs.ProcessSyncResponse(1_000_000, 1_100_000, 1_100_000, 1_200_000)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = cs.ServerToLocalTime(1_000_000)
		}
	})
}

func BenchmarkComputeClientTime(b *testing.B) {
	tf := NewTimeFilter(DefaultTimeFilterConfig())
	tf.Update(0, 100, 1)
	tf.Update(10, 100, 2)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = tf.ComputeClientTime(262_144)
		}
	})
}

func BenchmarkComputeServerTime(b *testing.B) {
	tf := NewTimeFilter(DefaultTimeFilterConfig())
	tf.Update(0, 100, 1)
	tf.Update(10, 100, 2)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = tf.ComputeServerTime(262_144)
		}
	})
}
