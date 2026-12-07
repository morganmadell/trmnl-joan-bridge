package joan

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeConnDetectsTLSAndCaptures(t *testing.T) {
	dir := t.TempDir()
	srv := New(Config{CaptureDir: dir})

	c1, c2 := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ServeConn(c1)
	}()

	// Send a minimal TLS ClientHello record: type 0x16, version 0x0301, len 4, body 4 bytes.
	c2.Write([]byte{0x16, 0x03, 0x01, 0x00, 0x04, 0x01, 0x02, 0x03, 0x04})
	c2.Close()
	<-done

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("capture files = %d, want 1", len(entries))
	}
	raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(raw), "RX 9 bytes") {
		t.Errorf("capture did not record the TLS ClientHello:\n%s", raw)
	}
}
