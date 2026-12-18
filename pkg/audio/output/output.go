// ABOUTME: Audio output interface definition
// ABOUTME: Common interface for audio playback backends
package output

// Output represents an audio output device
type Output interface {
	Open(sampleRate, channels, bitDepth int) error
	Write(samples []int32) error
	Close() error
	// Suspend pauses the output so its real-time callback stops firing (e.g.
	// while idle between streams), without destroying or reopening the driver
	// device. Open resumes a suspended output with the same format. This is
	// what lets the Player shed idle CPU without the audio-callback / reopen
	// risk that full Close/Open carries on constrained devices.
	Suspend() error
	SetVolume(volume int)
	SetMuted(muted bool)
}
