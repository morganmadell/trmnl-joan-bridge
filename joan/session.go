package joan

import (
	"bufio"
	"errors"
	"net"
	"os"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/pv3"
)

// ErrIdle reports a Session.Read that timed out before any message byte
// arrived. The underlying stream remains in sync and usable.
var ErrIdle = errors.New("no message within timeout")

// Session is the per-connection transport a PV3 session loop needs: read the
// next framed PV3 message (waiting up to timeout for it to begin) and write
// raw wire bytes. NetSession implements it over net.Conn; tests and custom
// transports can supply their own implementation.
type Session interface {
	Read(timeout time.Duration) (pv3.Message, error)
	Write(p []byte) error
}

const (
	defaultMessageTimeout = 30 * time.Second
	defaultWriteTimeout   = time.Minute
)

// NetSession adapts a net.Conn to Session. It waits up to timeout using
// Peek(1) so an idle timeout returns ErrIdle without consuming partial bytes,
// then reads one complete PV3 message under MessageTimeout. Every Write is
// bounded by WriteTimeout so a dropped link cannot leak a goroutine.
type NetSession struct {
	conn           net.Conn
	r              *bufio.Reader
	MessageTimeout time.Duration
	WriteTimeout   time.Duration
}

// NewNetSession wraps conn (and an optional pre-created reader r) as a
// NetSession with default message and write timeouts.
func NewNetSession(conn net.Conn, r *bufio.Reader) *NetSession {
	if r == nil {
		r = bufio.NewReader(conn)
	}
	return &NetSession{
		conn:           conn,
		r:              r,
		MessageTimeout: defaultMessageTimeout,
		WriteTimeout:   defaultWriteTimeout,
	}
}

// Read waits up to timeout for a message to start, then decodes one complete
// PV3 message. Returns ErrIdle if no byte arrives within timeout.
func (s *NetSession) Read(timeout time.Duration) (pv3.Message, error) {
	s.conn.SetReadDeadline(time.Now().Add(timeout))
	if _, err := s.r.Peek(1); err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, ErrIdle
		}
		return nil, err
	}
	msgTimeout := s.MessageTimeout
	if msgTimeout <= 0 {
		msgTimeout = defaultMessageTimeout
	}
	s.conn.SetReadDeadline(time.Now().Add(msgTimeout))
	return pv3.ReadMessage(s.r)
}

// Write sends p to the underlying connection under WriteTimeout.
func (s *NetSession) Write(p []byte) error {
	wt := s.WriteTimeout
	if wt <= 0 {
		wt = defaultWriteTimeout
	}
	s.conn.SetWriteDeadline(time.Now().Add(wt))
	_, err := s.conn.Write(p)
	return err
}
