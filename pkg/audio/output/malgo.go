// ABOUTME: Malgo-based audio output implementation with 24-bit support
// ABOUTME: Uses miniaudio library via malgo for true hi-res audio playback
package output

import (
	"context"
	"fmt"
	"log"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/0xk1f0/torque/pkg/audio"
	"github.com/gen2brain/malgo"
)

// PlaybackDevice describes a playback endpoint discoverable via miniaudio.
// Returned by ListPlaybackDevices and used to select a specific device when
// constructing a Malgo output.
type PlaybackDevice struct {
	Name      string
	IsDefault bool
	ID        malgo.DeviceID
}

type Malgo struct {
	ctx        context.Context
	cancel     context.CancelFunc
	malgoCtx   *malgo.AllocatedContext
	device     *malgo.Device
	deviceName string // empty = use default
	sampleRate int
	channels   int
	bitDepth   int
	volume     int
	muted      bool
	ready      bool

	// lastCB is a token updated (UnixNano) every time the real-time callback
	// runs. Open uses it to verify that a freshly initiated/started device is
	// actually driving output, so a backend that reports success but silently
	// fails to run the callback ("no audio") can be detected and re-inited.
	lastCB int64

	// Ring buffer for callback-based playback
	ringBuffer *RingBuffer
	// drained is signaled by the real-time callback each time it reads (and
	// thus frees) samples, so Write blocks on it instead of busy-polling when
	// the ring is full. Buffered so a drain notification is never lost.
	drained chan struct{}
	mu      sync.Mutex

	// scratch is reused by the audio callback so the real-time audio thread
	// never allocates (allocation churn there triggers GC stop-the-world
	// pauses that stall callbacks on constrained devices).
	scratch []int32
	// volScratch is reused by Write for volume-applied samples, guarded by mu.
	volScratch []int32
}

// RingBuffer provides thread-safe circular buffer for audio samples
type RingBuffer struct {
	buffer   []int32
	readPos  int
	writePos int
	size     int
	count    int // Number of samples currently in buffer
	mu       sync.Mutex
}

// NewRingBuffer creates a ring buffer with given capacity (in samples)
func NewRingBuffer(capacity int) *RingBuffer {
	return &RingBuffer{
		buffer: make([]int32, capacity),
		size:   capacity,
	}
}

// Write adds samples to the ring buffer
func (rb *RingBuffer) Write(samples []int32) int {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	written := 0
	for i := 0; i < len(samples) && rb.count < rb.size; i++ {
		rb.buffer[rb.writePos] = samples[i]
		rb.writePos++
		if rb.writePos == rb.size {
			rb.writePos = 0
		}
		rb.count++
		written++
	}
	return written
}

// Read retrieves samples from the ring buffer
func (rb *RingBuffer) Read(samples []int32) int {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	read := 0
	for i := 0; i < len(samples) && rb.count > 0; i++ {
		samples[i] = rb.buffer[rb.readPos]
		rb.readPos++
		if rb.readPos == rb.size {
			rb.readPos = 0
		}
		rb.count--
		read++
	}

	// Zero-fill remaining if underrun
	for i := read; i < len(samples); i++ {
		samples[i] = 0
	}

	return read
}

// Available returns the number of samples available to read
func (rb *RingBuffer) Available() int {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.count
}

// Free returns the number of free slots in the buffer
func (rb *RingBuffer) Free() int {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.size - rb.count
}

// Reset empties the ring in place without releasing its backing array, so the
// next stream starts silent instead of playing residual samples from the
// previous one. Safe to call while the audio callback is draining: it only
// retargets the read/write positions, never the buffer identity.
func (rb *RingBuffer) Reset() {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	rb.readPos = 0
	rb.writePos = 0
	rb.count = 0
}

// NewMalgo constructs a new malgo-backed audio output. deviceName selects a
// specific playback device by name (as reported by ListPlaybackDevices). An
// empty deviceName lets miniaudio pick the platform default.
func NewMalgo(deviceName string) Output {
	ctx, cancel := context.WithCancel(context.Background())

	return &Malgo{
		ctx:        ctx,
		cancel:     cancel,
		deviceName: deviceName,
		drained:    make(chan struct{}, 1),
		volume:     100,
		muted:      false,
	}
}

// ListPlaybackDevices enumerates every playback device miniaudio can see.
// It creates a fresh context and tears it down before returning, so it is
// safe to call before any player/device has been initialized.
func ListPlaybackDevices() ([]PlaybackDevice, error) {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, fmt.Errorf("init malgo context: %w", err)
	}
	defer func() {
		_ = ctx.Uninit()
		ctx.Free()
	}()

	infos, err := ctx.Devices(malgo.Playback)
	if err != nil {
		return nil, fmt.Errorf("enumerate playback devices: %w", err)
	}

	out := make([]PlaybackDevice, 0, len(infos))
	for _, info := range infos {
		out = append(out, PlaybackDevice{
			Name:      info.Name(),
			IsDefault: info.IsDefault != 0,
			ID:        info.ID,
		})
	}
	return out, nil
}

// matchDevice picks a PlaybackDevice from a list based on a requested name.
//
// Empty requested name -> the device with IsDefault set, else the first in
// the list, else nil if the list is empty (caller falls back to whatever
// miniaudio's default-config path does).
//
// Non-empty requested name -> exact Name match first, then short-name match
// (the text before the first ", "). Miniaudio's Linux/ALSA backend builds
// device names from snd_device_name_hint's DESC field, which follows a
// "<card-short>, <stream-description>" convention, so users naturally try
// just the short part. If the short-name match is ambiguous, we error out
// instead of picking one silently.
//
// Fail-loud on no-match: the error lists every available device name, each
// quoted with %q so embedded commas are distinguishable from the list
// separator. Silent fallback to default is the behavior this feature
// exists to correct.
func matchDevice(devices []PlaybackDevice, requested string) (*PlaybackDevice, error) {
	if requested == "" {
		if len(devices) == 0 {
			return nil, nil
		}
		for i := range devices {
			if devices[i].IsDefault {
				return &devices[i], nil
			}
		}
		return &devices[0], nil
	}
	for i := range devices {
		if devices[i].Name == requested {
			return &devices[i], nil
		}
	}
	var shortMatches []int
	for i, d := range devices {
		if idx := strings.Index(d.Name, ", "); idx > 0 && d.Name[:idx] == requested {
			shortMatches = append(shortMatches, i)
		}
	}
	if len(shortMatches) == 1 {
		return &devices[shortMatches[0]], nil
	}
	if len(devices) == 0 {
		return nil, fmt.Errorf("audio device %q not found (no playback devices available)", requested)
	}
	quoted := make([]string, len(devices))
	for i, d := range devices {
		quoted[i] = fmt.Sprintf("%q", d.Name)
	}
	sort.Strings(quoted)
	if len(shortMatches) > 1 {
		return nil, fmt.Errorf("audio device %q is ambiguous (matches %d devices by short name); use the full quoted name. Available: %s", requested, len(shortMatches), strings.Join(quoted, ", "))
	}
	return nil, fmt.Errorf("audio device %q not found; available: %s", requested, strings.Join(quoted, ", "))
}

func (m *Malgo) Open(sampleRate, channels, bitDepth int) error {
	// NOTE: unlike most methods, Open manages m.mu explicitly so it can release
	// the lock while verifying the callback heartbeat (up to 2 s) after
	// startDevice. Do NOT add `defer m.mu.Unlock()` here; every return path
	// unlocks before returning.
	m.mu.Lock()

	// Drop any drain notifications left over from a previous stream/format so
	// the first full-ring block on the new device waits on a fresh callback
	// drain rather than a stale one.
	for {
		select {
		case <-m.drained:
		default:
			goto drained
		}
	}
drained:

	// If a device is already open and running the same format, reuse it —
	// re-syncing to silence first (samples left in the ring from the previous
	// stream would otherwise play at the head of the new one). This is the hot
	// path for a stream restart while the device never went idle.
	if m.device != nil && m.sampleRate == sampleRate && m.channels == channels && m.bitDepth == bitDepth {
		m.ringBuffer.Reset()
		log.Printf("Audio output already initialized with same format, reusing device")
		m.mu.Unlock()
		return nil
	}

	// Otherwise a (re)init: tear down any old device — either a format change
	// or a device closed for idle by Suspend — then build a fresh one on the
	// same context. A clean re-init is the most reliable way to bring the
	// device back (resuming via the backend's internal stop->start is the
	// flaky path), and it is the same code path that first opened it.
	if m.device != nil {
		log.Printf("Format change detected (%dHz/%dch/%dbit -> %dHz/%dch/%dbit), reinitializing device",
			m.sampleRate, m.channels, m.bitDepth, sampleRate, channels, bitDepth)
		if err := m.closeDevice(); err != nil {
			m.mu.Unlock()
			return fmt.Errorf("failed to close old device: %w", err)
		}
	}

	if m.malgoCtx == nil {
		ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
		if err != nil {
			m.mu.Unlock()
			return fmt.Errorf("failed to initialize malgo context: %w", err)
		}
		m.malgoCtx = ctx
	}

	var format malgo.FormatType
	switch bitDepth {
	case 16:
		format = malgo.FormatS16
	case 24:
		format = malgo.FormatS24
	case 32:
		format = malgo.FormatS32
	default:
		m.mu.Unlock()
		return fmt.Errorf("unsupported bit depth: %d (supported: 16, 24, 32)", bitDepth)
	}

	m.ringBuffer = NewRingBuffer((sampleRate * channels * 80) / 1000)

	// Capture the callback heartbeat before Init/Start so verification below
	// can observe it actually advance.
	before := atomic.LoadInt64(&m.lastCB)
	label, err := m.startDeviceLocked(sampleRate, channels, bitDepth, format)
	m.mu.Unlock()
	if err != nil {
		return fmt.Errorf("failed to initialize playback device: %w", err)
	}

	// InitDevice/Start can report success while the backend silently fails to
	// run the real-time callback (a known failure mode on some ALSA/bcm2835
	// paths after a stop/reopen) — that is literally the "no audio" symptom.
	// Verify the callback is really running and recover with one clean re-init
	// if it isn't, so a silent failure becomes a detected, logged,
	// automatically-retried one instead of dead air.
	if !m.callbackAdvanced(before, 2*time.Second) {
		log.Printf("Audio output: callback did not start on first init; re-initializing device")
		m.mu.Lock()
		if cerr := m.closeDevice(); cerr != nil {
			m.mu.Unlock()
			return fmt.Errorf("re-init: failed to close device: %w", cerr)
		}
		before2 := atomic.LoadInt64(&m.lastCB)
		label2, err2 := m.startDeviceLocked(sampleRate, channels, bitDepth, format)
		m.mu.Unlock()
		if err2 != nil {
			return fmt.Errorf("audio output re-init failed: %w", err2)
		}
		_ = label2
		if !m.callbackAdvanced(before2, 2*time.Second) {
			return fmt.Errorf("audio output callback failed to start, even after device re-init")
		}
		log.Printf("Audio output recovered after device re-init")
	}

	log.Printf("Audio output initialized: device=%s %dHz/%dch/%d-bit period=%dms (malgo/%s)",
		label, sampleRate, channels, bitDepth, 20, formatName(format))

	return nil
}

// startDeviceLocked creates and starts the playback device for the requested
// format on the current context, then publishes the stream format before
// startDevice is called so the real-time callback never observes unset fields
// (checked under -race). The stream format must already be validated. Caller
// must hold m.mu. Returns a human-readable device label for logging.
func (m *Malgo) startDeviceLocked(sampleRate, channels, bitDepth int, format malgo.FormatType) (string, error) {
	deviceConfig := malgo.DefaultDeviceConfig(malgo.Playback)
	deviceConfig.Playback.Format = format
	deviceConfig.Playback.Channels = uint32(channels)
	deviceConfig.SampleRate = uint32(sampleRate)
	deviceConfig.Alsa.NoMMap = 1
	// Pin the period to 20 ms instead of miniaudio's default low-latency
	// 10 ms. Several backends (bcm2835 ALSA on Pi, PulseAudio/PipeWire on
	// some Intel Smart Sound paths — see mackron/miniaudio#877) silently
	// round the requested 10 ms period to a different internal value and
	// then stall the audio callback after a few invocations. Asking for
	// 20 ms lands inside the safer range used by miniaudio's own backend
	// defaults and gives the driver enough headroom that the negotiated
	// period matches what we asked. ~20 ms of added pipeline latency is
	// invisible inside Sendspin's 200+ ms scheduler budget.
	deviceConfig.PeriodSizeInMilliseconds = 20

	// Resolve the playback device (see matchDevice).
	infos, err := m.malgoCtx.Devices(malgo.Playback)
	if err != nil {
		return "", fmt.Errorf("enumerate playback devices: %w", err)
	}
	catalog := make([]PlaybackDevice, 0, len(infos))
	for _, info := range infos {
		catalog = append(catalog, PlaybackDevice{
			Name:      info.Name(),
			IsDefault: info.IsDefault != 0,
			ID:        info.ID,
		})
	}
	chosen, err := matchDevice(catalog, m.deviceName)
	if err != nil {
		return "", err
	}

	// Hand miniaudio a pointer to the selected device ID, pinned across the
	// cgo call so Go 1.21+'s pointer check accepts it. Pinning &chosen.ID[0]
	// directly would fail because chosen lives inside a []PlaybackDevice whose
	// containing heap object also holds the Go string Name, which cgo's
	// recursive scan would find unpinned. Copying the ID bytes into a
	// standalone []byte isolates the pointer target.
	var pinner runtime.Pinner
	defer pinner.Unpin()
	chosenLabel := "(miniaudio default)"
	if chosen != nil {
		idBuf := append([]byte(nil), chosen.ID[:]...)
		pinner.Pin(&idBuf[0])
		deviceConfig.Playback.DeviceID = unsafe.Pointer(&idBuf[0])
		if chosen.IsDefault {
			chosenLabel = fmt.Sprintf("%q (default)", chosen.Name)
		} else {
			chosenLabel = fmt.Sprintf("%q", chosen.Name)
		}
	}

	onSamples := func(pOutputSample, pInputSamples []byte, frameCount uint32) {
		m.dataCallback(pOutputSample, frameCount)
	}
	deviceCallbacks := malgo.DeviceCallbacks{Data: onSamples}

	device, err := malgo.InitDevice(m.malgoCtx.Context, deviceConfig, deviceCallbacks)
	if err != nil {
		return "", err
	}

	// Publish the stream format before starting the device: malgo spawns the
	// audio callback on its own thread when device.Start() is called, and
	// dataCallback reads m.channels/m.bitDepth.
	m.sampleRate = sampleRate
	m.channels = channels
	m.bitDepth = bitDepth

	if err := device.Start(); err != nil {
		device.Uninit()
		return "", err
	}

	m.device = device
	m.ready = true
	return chosenLabel, nil
}

// callbackAdvanced reports whether the real-time audio callback has run at
// least once since the given heartbeat snapshot within the timeout. Used by
// Open to confirm a freshly created/started device is driving output and not
// just reporting a successful init.
func (m *Malgo) callbackAdvanced(since int64, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		if atomic.LoadInt64(&m.lastCB) > since {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Suspend closes the device (stopping its real-time callback) so it stops
// burning idle CPU between streams — the callback would otherwise keep firing
// at the device period, converting silence, for the life of the process. It
// fully releases the ALSA device; the next Open with the same format rebuilds
// it through the normal (now heartbeat-verified) init path. Caller must not be
// the audio callback goroutine; serialized with Write by m.mu. The callback
// thread never takes m.mu, so device.Stop() inside closeDevice cannot
// deadlock here.
func (m *Malgo) Suspend() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.device == nil {
		return nil
	}
	log.Printf("Audio output going idle: closing device")
	return m.closeDevice()
}

// Write queues audio samples for playback.
// Writes in passes if the ring is too small to absorb the whole buffer
// at once, waiting for the audio callback to drain space between passes.
// Buffers larger than the ring (e.g. Music Assistant's ~85 ms PCM chunks
// against a 80 ms ring) succeed as long as the callback keeps draining.
// Returns an error only if no drain progress occurs for maxStallTime,
// which indicates the audio callback itself has stalled.
func (m *Malgo) Write(samples []int32) error {
	// Serialize with control ops and reuse a volume scratch (no per-chunk
	// allocation); volume/mute can no longer race the writer. The audio
	// callback never takes this mutex, so no deadlock.
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return fmt.Errorf("output not initialized")
	}

	const (
		maxStallTime = 50 * time.Millisecond
	)

	volumedSamples := applyVolumeScratch(samples, m.volume, m.muted, &m.volScratch)

	written := 0
	lastProgress := time.Now()
	for written < len(volumedSamples) {
		n := m.ringBuffer.Write(volumedSamples[written:])
		if n > 0 {
			written += n
			lastProgress = time.Now()
			continue
		}

		// Ring is full this pass. Block until the audio callback drains space
		// (m.drained is signaled after every callback read) instead of
		// busy-polling at millisecond intervals — a stalled callback was
		// turning this into a ~kHz spin. If we go too long with zero progress,
		// the callback has likely stalled for real: give up on the stall
		// deadline and drop the remainder rather than block the producer
		// indefinitely.
		if time.Since(lastProgress) > maxStallTime {
			dropped := len(volumedSamples) - written
			return fmt.Errorf("ring buffer stalled, dropped %d of %d samples after %v with no drain progress",
				dropped, len(volumedSamples), maxStallTime)
		}
		timeout := maxStallTime - time.Since(lastProgress)
		select {
		case <-m.drained:
			lastProgress = time.Now()
		case <-time.After(timeout):
		}
	}

	return nil
}

// dataCallback fills the audio output buffer on the real-time audio thread, so
// it must not allocate in the steady state: scratch is grown once and reused
// (miniaudio calls the callback from a single thread per device).
func (m *Malgo) dataCallback(pOutput []byte, frameCount uint32) {
	// Heartbeat: lets Open verify the callback is actually running after a
	// device init/start (see callbackAdvanced).
	atomic.StoreInt64(&m.lastCB, time.Now().UnixNano())

	totalSamples := int(frameCount) * m.channels
	if cap(m.scratch) < totalSamples {
		m.scratch = make([]int32, totalSamples)
	}
	samples := m.scratch[:totalSamples]

	m.ringBuffer.Read(samples)

	// The callback (real-time audio thread) has drained samples, so space was
	// freed in the ring. Wake any producer blocked in Write so it can push
	// more audio — this is what turns Write's full-ring wait into an
	// event-driven block instead of a busy-poll.
	select {
	case m.drained <- struct{}{}:
	default:
	}

	switch m.bitDepth {
	case 16:
		m.write16Bit(pOutput, samples)
	case 24:
		m.write24Bit(pOutput, samples)
	case 32:
		m.write32Bit(pOutput, samples)
	}
}

// write16Bit converts int32 samples to 16-bit output
func (m *Malgo) write16Bit(output []byte, samples []int32) {
	for i, sample := range samples {
		sample16 := audio.SampleToInt16(sample)
		output[i*2] = byte(sample16)
		output[i*2+1] = byte(sample16 >> 8)
	}
}

// write24Bit converts int32 samples to 24-bit output (3 bytes per sample)
func (m *Malgo) write24Bit(output []byte, samples []int32) {
	for i, sample := range samples {
		output[i*3] = byte(sample)
		output[i*3+1] = byte(sample >> 8)
		output[i*3+2] = byte(sample >> 16)
	}
}

// write32Bit converts int32 samples to 32-bit output
func (m *Malgo) write32Bit(output []byte, samples []int32) {
	for i, sample := range samples {
		// Left-shift 24-bit value to fill the upper bits of the 32-bit container
		sample32 := sample << 8
		output[i*4] = byte(sample32)
		output[i*4+1] = byte(sample32 >> 8)
		output[i*4+2] = byte(sample32 >> 16)
		output[i*4+3] = byte(sample32 >> 24)
	}
}

func (m *Malgo) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.closeDevice(); err != nil {
		return err
	}

	if m.malgoCtx != nil {
		if err := m.malgoCtx.Uninit(); err != nil {
			log.Printf("Warning: malgo context uninit error: %v", err)
		}
		m.malgoCtx.Free()
		m.malgoCtx = nil
	}

	m.cancel()
	return nil
}

// closeDevice stops and uninitializes the device; caller must hold m.mu.
func (m *Malgo) closeDevice() error {
	if m.device != nil {
		if err := m.device.Stop(); err != nil {
			log.Printf("Warning: device stop error: %v", err)
		}
		m.device.Uninit()
		m.device = nil
		m.ready = false
	}
	return nil
}

func (m *Malgo) SetVolume(volume int) {
	if volume < 0 {
		volume = 0
	}
	if volume > 100 {
		volume = 100
	}
	m.mu.Lock()
	m.volume = volume
	m.mu.Unlock()
	log.Printf("Volume set to %d", volume)
}

func (m *Malgo) SetMuted(muted bool) {
	m.mu.Lock()
	m.muted = muted
	m.mu.Unlock()
	log.Printf("Muted: %v", muted)
}

func (m *Malgo) GetVolume() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.volume
}

func (m *Malgo) IsMuted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.muted
}

func formatName(format malgo.FormatType) string {
	switch format {
	case malgo.FormatS16:
		return "S16"
	case malgo.FormatS24:
		return "S24"
	case malgo.FormatS32:
		return "S32"
	default:
		return fmt.Sprintf("Unknown(%d)", format)
	}
}
