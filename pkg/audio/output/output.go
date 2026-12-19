// ABOUTME: Audio output interface definition
// ABOUTME: Common interface for audio playback backends
package output

// Output represents an audio output device
type Output interface {
	Open(sampleRate, channels, bitDepth int) error
	Write(samples []int32) error
	Close() error
	// Suspend tears down the output so its real-time callback stops firing
	// (e.g. while idle between streams), shedding idle CPU. Close is process
	// shutdown; Suspend is transient idle. Open afterwards rebuilds the
	// device and verifies it is actually producing output before returning.
	Suspend() error
	SetVolume(volume int)
	SetMuted(muted bool)
}
