// ABOUTME: Audio output interface definition
// ABOUTME: Common interface for audio playback backends
package output

// Output represents an audio output device
type Output interface {
	Open(sampleRate, channels, bitDepth int) error
	Write(samples []int32) error
	Close() error
	SetVolume(volume int)
	SetMuted(muted bool)
}

// Suspender is implemented by outputs that can release their device while no
// stream is active. A following Open must bring the device back.
type Suspender interface {
	Suspend() error
}
