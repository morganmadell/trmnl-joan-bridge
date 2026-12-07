package joan

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// maxTXDump caps how many bytes of each server→device write a capture records.
// A full frame is ~100–200 KB of mostly compressed pixels; its headers are
// what matter for protocol bring-up.
const maxTXDump = 256

// recordingConn wraps a net.Conn and writes timestamped hex dumps of every RX
// chunk (in full) and every TX chunk (truncated to maxTXDump) to a capture
// file. Capture I/O errors are ignored so diagnostics never disrupt a panel.
type recordingConn struct {
	net.Conn
	mu   sync.Mutex
	f    *os.File
	path string
}

func newRecordingConn(conn net.Conn, dir string) (*recordingConn, error) {
	remote := conn.RemoteAddr().String()
	safeRemote := strings.NewReplacer(":", "_", "[", "", "]", "").Replace(remote)
	name := fmt.Sprintf("joan-%s-%s.txt", time.Now().Format("20060102-150405.000"), safeRemote)
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(f, "# trmnl-joan-bridge capture\n# remote %s\n# start  %s\n\n",
		remote, time.Now().Format(time.RFC3339))
	return &recordingConn{Conn: conn, f: f, path: path}, nil
}

func (c *recordingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.record("RX", p[:n], n)
	}
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
		c.note("RX " + err.Error())
	}
	return n, err
}

func (c *recordingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.record("TX", p[:min(n, maxTXDump)], n)
	}
	if err != nil {
		c.note("TX " + err.Error())
	}
	return n, err
}

func (c *recordingConn) record(dir string, shown []byte, total int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	note := ""
	if len(shown) < total {
		note = fmt.Sprintf(" (first %d shown)", len(shown))
	}
	fmt.Fprintf(c.f, "%s %s %d bytes%s\n%s\n",
		time.Now().Format("15:04:05.000"), dir, total, note, hex.Dump(shown))
}

func (c *recordingConn) note(event string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(c.f, "%s %s\n\n", time.Now().Format("15:04:05.000"), event)
}

func (c *recordingConn) closeCapture() error {
	c.note("server closes connection")
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.f.Close()
}

// tlsRecordHandshake is the content-type byte of a TLS handshake record
// (ClientHello). Plaintext PV3 begins with version 3 (0x03), never 0x16.
const tlsRecordHandshake = 0x16

// startsWithTLS peeks at the first byte of r without consuming it to detect a
// device whose firmware expects TLS instead of plaintext PV3.
func startsWithTLS(r *bufio.Reader) bool {
	b, err := r.Peek(1)
	return err == nil && b[0] == tlsRecordHandshake
}

// drainTLSRecord discards one complete TLS record so a capture file records
// the full ClientHello before the connection closes.
func drainTLSRecord(r *bufio.Reader) {
	hdr, err := r.Peek(5)
	if err != nil {
		return
	}
	r.Discard(5 + int(binary.BigEndian.Uint16(hdr[3:5])))
}
