package awg

import (
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
)

// sendErrorsEvery: at most one WARN about failed sends per tunnel in this
// time (a device without a route retries every few seconds, and every data
// packet fails).
const sendErrorsEvery = time.Minute

// sendErrors counts the sends the socket refused and logs them sparingly.
// The device neither counts nor returns them, it only passes them to its
// logger.
type sendErrors struct {
	log *slog.Logger
	n   atomic.Uint64

	mu      sync.Mutex
	last    time.Time // the last WARN
	skipped uint64    // not logged since
}

func (s *sendErrors) note(err error, now time.Time) {
	s.n.Add(1)
	s.mu.Lock()
	if !s.last.IsZero() && now.Sub(s.last) < sendErrorsEvery {
		s.skipped++
		s.mu.Unlock()
		return
	}
	skipped := s.skipped
	s.last, s.skipped = now, 0
	s.mu.Unlock()
	attrs := []any{"error", err}
	if skipped > 0 {
		attrs = append(attrs, "repeated", skipped)
	}
	s.log.Warn("tunnel packets not sent", attrs...)
}

// sendError is the error of a failed send in a record of the device's error
// log ("… - Failed to send data packets: …", "… handshake initiation: …",
// "… handshake response: …"); nil for any other record, for a send that
// succeeded when repeated without UDP segmentation offload, and for a socket
// closed together with the tunnel.
func sendError(format string, args []any) error {
	if len(args) == 0 || !strings.Contains(format, "Failed to send ") {
		return nil
	}
	err, _ := args[len(args)-1].(error)
	if gso, ok := errors.AsType[conn.ErrUDPGSODisabled](err); ok {
		err = gso.RetryErr
	}
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
