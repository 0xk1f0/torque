// ABOUTME: Regression tests for playback after a reconnect and for releasing
// ABOUTME: the output device while no stream is active.
package sendspin

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xk1f0/torque/pkg/audio"
	"github.com/0xk1f0/torque/pkg/protocol/secure"
	"github.com/coder/websocket"
)

// fakeOutput models a real device: samples are only audible while it is open.
type fakeOutput struct {
	mu       sync.Mutex
	open     bool
	opens    int
	suspends int
	played   int // chunks accepted while open
	rejected int // chunks written while closed (silence for the listener)
}

func (f *fakeOutput) Open(int, int, int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open = true
	f.opens++
	return nil
}

func (f *fakeOutput) Write([]int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.open {
		f.rejected++
		return errors.New("output not initialized")
	}
	f.played++
	return nil
}

func (f *fakeOutput) Suspend() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open = false
	f.suspends++
	return nil
}

func (f *fakeOutput) Close() error  { return f.Suspend() }
func (f *fakeOutput) SetVolume(int) {}
func (f *fakeOutput) SetMuted(bool) {}
func (f *fakeOutput) get() (opens, suspends, played, rejected int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens, f.suspends, f.played, f.rejected
}

// startDroppingPlayer connects a Player to a peer that streams on every
// connection except the first silentConns, and drops the first connection
// after it has gone idle, forcing one reconnect.
func startDroppingPlayer(t *testing.T, out *fakeOutput, silentConns int32, tweak func(*Player)) *Player {
	t.Helper()
	longTerm, err := secure.NewPSK()
	if err != nil {
		t.Fatal(err)
	}
	serverID, err := secure.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewFileStore(t.TempDir() + "/pairings.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutRecord(longTerm); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	clock := func() int64 { return time.Since(start).Microseconds() }
	var conns atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		n := conns.Add(1)
		if n <= silentConns {
			// Session comes up but nothing plays before the drop.
			time.AfterFunc(700*time.Millisecond, func() { _ = ws.CloseNow() })
		}
		handlePeerConn(t, ws, serverID, longTerm, clock, func() {
			if n <= silentConns {
				_ = ws.CloseNow()
			}
		})
		if n == 1 {
			time.Sleep(1500 * time.Millisecond) // stream (~0.4s) ends, then idle
			_ = ws.CloseNow()
		}
	}))
	t.Cleanup(hs.Close)

	id, err := secure.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPlayer(Config{
		ServerAddr:    strings.TrimPrefix(hs.URL, "http://"),
		Identity:      id,
		Name:          "player",
		Store:         store,
		BufferMs:      100,
		MaxSampleRate: 48000,
		MaxBitDepth:   16,
		Output:        out,
		OnError:       func(error) {},
		Reconnect:     ReconnectConfig{Enabled: true, InitialDelay: 50 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tweak != nil {
		tweak(p)
	}
	t.Cleanup(func() { _ = p.Close() })
	if err := p.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return p
}

// play -> stream/end -> idle -> connection drop -> reconnect -> play.
func TestPlayer_PlaysAfterIdleReconnect(t *testing.T) {
	out := &fakeOutput{}
	startDroppingPlayer(t, out, 0, nil)

	time.Sleep(1200 * time.Millisecond)
	_, _, before, _ := out.get()
	if before == 0 {
		t.Fatal("first stream never played")
	}
	time.Sleep(3 * time.Second)
	opens, suspends, played, rejected := out.get()
	t.Logf("opens=%d suspends=%d played before=%d after=%d rejected=%d", opens, suspends, before, played, rejected)
	if opens < 2 || played <= before || rejected > 0 {
		t.Fatal("no playback after reconnect")
	}
}

// Idle since process start, connection drops, then the first ever stream.
func TestPlayer_FirstStreamAfterReconnect(t *testing.T) {
	out := &fakeOutput{}
	startDroppingPlayer(t, out, 1, nil)
	time.Sleep(3 * time.Second)
	opens, _, played, _ := out.get()
	t.Logf("opens=%d played=%d", opens, played)
	if played == 0 {
		t.Fatal("output never opened after reconnect: silence")
	}
}

// The output is released only once idleDelay passes, then reopened by the
// next stream even though that stream arrives on a new connection.
func TestPlayer_SuspendsWhenIdleAndResumes(t *testing.T) {
	out := &fakeOutput{}
	startDroppingPlayer(t, out, 0, func(p *Player) { p.idleDelay = 200 * time.Millisecond })

	waitFor(t, 3*time.Second, func() bool { _, s, _, _ := out.get(); return s == 1 }, "output suspended while idle")
	_, _, before, _ := out.get()
	waitFor(t, 5*time.Second, func() bool { o, _, n, _ := out.get(); return o == 2 && n > before }, "output reopened and playing")
	waitFor(t, 3*time.Second, func() bool { _, s, _, _ := out.get(); return s >= 2 }, "output suspended again")
	if _, _, _, rejected := out.get(); rejected != 0 {
		t.Fatalf("%d chunks written to a closed output", rejected)
	}
}

// A suspend whose timer already fired must not close a newer stream's device.
func TestPlayer_StaleIdleSuspendIgnored(t *testing.T) {
	out := &fakeOutput{}
	p, err := NewPlayer(Config{Output: out})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	f := audio.Format{Codec: "pcm", SampleRate: 48000, Channels: 2, BitDepth: 16}
	p.onStreamStart(f)
	p.onStreamEnd()
	p.stateMu.Lock()
	gen := p.idleGen
	p.stateMu.Unlock()
	p.onStreamStart(f)
	p.suspendIfIdle(gen)
	if _, suspends, _, _ := out.get(); suspends != 0 {
		t.Fatal("stale idle timer suspended an active output")
	}
}
