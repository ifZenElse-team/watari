package netstack_test

import (
	"errors"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/netstack"
)

// The original race in its pure form: the stack sends a packet (WriteNotify)
// and there is no reader, so the send on incomingPacket waits; Close in the
// original closes the channel, and the waiting gVisor goroutine panics with
// "send on closed channel" (recover is impossible in a goroutine we do not
// own, so the process crashes). With the fixed copy WriteNotify is released
// by closed, the packet is dropped, and Read returns os.ErrClosed.
func TestWriteNotifyDuringClose(t *testing.T) {
	for range 50 {
		dev, tnet, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.9.0.1")}, nil, 1280)
		if err != nil {
			t.Fatal(err)
		}
		c, err := tnet.DialUDPAddrPort(netip.AddrPort{}, netip.MustParseAddrPort("10.9.0.2:9"))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for range 4 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					// Errors after Close are expected; all that matters is that the stack calls WriteNotify.
					_, _ = c.Write([]byte("packet without a reader"))
				}
			})
		}
		time.Sleep(2 * time.Millisecond) // the senders get stuck in WriteNotify
		if err := dev.Close(); err != nil {
			t.Fatal(err)
		}
		if err := dev.Close(); err != nil { // a repeated Close is safe
			t.Fatal(err)
		}
		close(stop)
		_ = c.Close()
		wg.Wait()

		bufs := [][]byte{make([]byte, 2048)}
		if _, err := dev.Read(bufs, []int{0}, 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close: %v, want os.ErrClosed", err)
		}
	}
}

// A Read waiting for a packet is released by Close.
func TestReadUnblocksOnClose(t *testing.T) {
	dev, _, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.9.0.1")}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := dev.Read([][]byte{make([]byte, 2048)}, []int{0}, 0)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	_ = dev.Close()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Read was not released by Close")
	}
}
