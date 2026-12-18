package output

import (
	"sync"
	"testing"
	"time"
)

// TestMalgoWriteDrainsWithoutDeadlock drives Malgo.Write against a simulated
// real-time callback (a goroutine that drains the ring and signals m.drained),
// with a ring smaller than the submitted buffer so Write must block on the
// drain signal. It guards the event-driven full-ring wait introduced when the
// 1ms busy-poll was removed: a deadlock or a lost wakeup here would stall the
// producer and translate directly into no/choppy audio on a real device.
func TestMalgoWriteDrainsWithoutDeadlock(t *testing.T) {
	m := NewMalgo("").(*Malgo)

	m.mu.Lock()
	m.ready = true
	m.running = true
	m.ringBuffer = NewRingBuffer(400) // much smaller than the 4000-sample submit
	m.mu.Unlock()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		scratch := make([]int32, 32)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			m.ringBuffer.Read(scratch)
			select {
			case m.drained <- struct{}{}:
			default:
			}
		}
	}()

	// Run Write a few times to shake out missed-wakeup / lost-signal races.
	for i := 0; i < 20; i++ {
		if err := m.Write(make([]int32, 4000)); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("Write %d returned error: %v", i, err)
		}
	}

	close(stop)
	wg.Wait()
}
