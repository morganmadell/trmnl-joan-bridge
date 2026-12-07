package joan

import (
	"bufio"
	"bytes"
	"image"
	"log"
	"net"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/pv3"
)

// Config configures a PV3 Server. All callbacks and CaptureDir are optional;
// a zero Panel defaults to pv3.Joan6.
type Config struct {
	// Panel describes the connected display's geometry and scan order.
	// Zero value defaults to pv3.Joan6.
	Panel pv3.Panel
	// CaptureDir, when non-empty, writes a hex-dump capture of every device
	// connection to this directory for hardware bring-up and debugging.
	CaptureDir string
	// OnHello is invoked whenever a panel sends a Hello heartbeat.
	OnHello func(pv3.Hello)
	// OnTouch is invoked whenever the screen is tapped, with raw panel
	// coordinates. In the default session loop it runs before the frame store
	// is loaded, so calling Server.SetImage inside OnTouch pushes the updated
	// image in the same exchange.
	OnTouch func(pv3.Touch)
	// ServeSession optionally replaces the default per-connection session loop
	// for hardware models with a different handshake or packet pacing. When
	// nil, the standard Joan 6 heartbeat loop runs.
	ServeSession func(s Session, store *FrameStore, remote string)
}

// Server serves PV3 frames to Joan e-ink panels over TCP.
type Server struct {
	cfg   Config
	panel pv3.Panel
	store *FrameStore
}

// New creates a Server with the given Config.
func New(cfg Config) *Server {
	panel := cfg.Panel
	if panel.W == 0 || panel.H == 0 {
		panel = pv3.Joan6
	}
	return &Server{
		cfg:   cfg,
		panel: panel,
		store: &FrameStore{},
	}
}

// Panel returns the pv3.Panel configured for this server.
func (s *Server) Panel() pv3.Panel { return s.panel }

// FrameStore returns the server's shared FrameStore.
func (s *Server) FrameStore() *FrameStore { return s.store }

// SetImage packs img for the configured Panel and stores it as the current
// frame for connected panels. Safe to call from any goroutine.
func (s *Server) SetImage(img image.Image) {
	s.store.Set(s.panel.Pack(img))
}

// SetPacked stores an already-packed framebuffer (s.Panel().FrameSize() bytes)
// as the current frame. Safe to call from any goroutine.
func (s *Server) SetPacked(packed []byte) {
	s.store.Set(packed)
}

// ListenAndServe listens on TCP addr and serves incoming Joan connections.
func (s *Server) ListenAndServe(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Printf("listening on %s", addr)
	return s.Serve(ln)
}

// Serve accepts incoming connections on ln and serves each in its own goroutine.
func (s *Server) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.ServeConn(conn)
	}
}

// ServeConn serves a single panel connection for its full lifetime and closes
// conn before returning.
func (s *Server) ServeConn(conn net.Conn) {
	defer conn.Close()
	remote := conn.RemoteAddr().String()
	log.Printf("[%s] connected", remote)

	if s.cfg.CaptureDir != "" {
		rc, err := newRecordingConn(conn, s.cfg.CaptureDir)
		if err != nil {
			log.Printf("[%s] capture disabled for this connection: %v", remote, err)
		} else {
			defer rc.closeCapture()
			conn = rc
			log.Printf("[%s] capturing to %s", remote, rc.path)
		}
	}

	r := bufio.NewReader(conn)
	conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
	if startsWithTLS(r) {
		log.Printf("[%s] device opened a TLS handshake: plaintext PV3 cannot serve encrypted firmware — closing", remote)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		drainTLSRecord(r)
		return
	}

	s.ServeSession(NewNetSession(conn, r), remote)
}

// ServeSession runs the configured session loop over sess (useful for tests
// and custom transports).
func (s *Server) ServeSession(sess Session, remote string) {
	if s.cfg.ServeSession != nil {
		s.cfg.ServeSession(sess, s.store, remote)
		return
	}
	s.serveStandard(sess, remote)
}

// serveStandard runs the heartbeat exchange policy for thin-client PV3 panels
// (Joan 6). On each Hello or Touch, callbacks run, a Session ACK is sent
// addressed to the device's UUID, and when the stored framebuffer is new it is
// pushed as a partial update (if a confirmed baseline exists and the dirty
// rectangle qualifies) or a full frame.
//
// lastDisplayed is local to the connection and updated only when pv3.ImageAck
// arrives, so the first push of any connection or reconnect is always full and
// a partial is only ever diffed against a confirmed screen state.
func (s *Server) serveStandard(sess Session, remote string) {
	var lastDisplayed []byte
	id, known := pv3.DefaultUUID, false

	for {
		msg, err := sess.Read(5 * time.Minute)
		if err != nil {
			log.Printf("[%s] disconnected: %v", remote, err)
			return
		}
		switch m := msg.(type) {
		case pv3.Touch:
			log.Printf("[%s] touch (%d,%d)", remote, m.X, m.Y)
			if s.cfg.OnTouch != nil {
				s.cfg.OnTouch(m)
			}
		case pv3.Hello:
			if !m.UUID.IsZero() && (!known || m.UUID != id) {
				id, known = m.UUID, true
				log.Printf("[%s] device %s", remote, id)
			}
			if s.cfg.OnHello != nil {
				s.cfg.OnHello(m)
			}
		case pv3.Unknown:
			log.Printf("[%s] unrecognised message, type %d (%d bytes)", remote, m.Type, m.Len)
		}

		packed, version, isNew := s.store.Load()
		if len(packed) == 0 {
			log.Printf("[%s] no frame ready", remote)
			return
		}

		ack := pv3.SessionACK(id)
		if err := sess.Write(ack); err != nil {
			log.Printf("[%s] write ack: %v", remote, err)
			return
		}
		if !isNew {
			log.Printf("[%s] heartbeat ACK", remote)
			continue
		}

		// Identical content re-pushed by a periodic poll: the device already
		// displays it, so mark delivered without repainting.
		if lastDisplayed != nil && bytes.Equal(packed, lastDisplayed) {
			s.store.MarkSent(version)
			log.Printf("[%s] image unchanged — heartbeat ACK", remote)
			continue
		}

		frame, mode := encodeFor(s.panel, lastDisplayed, packed, id)
		if err := sess.Write(frame); err != nil {
			log.Printf("[%s] write frame: %v", remote, err)
			return
		}
		log.Printf("[%s] pushed %s frame (%d bytes)", remote, mode, len(ack)+len(frame))

		// Joan replies with an image ACK ~1.6s after rendering. Confirming here
		// both records the baseline for the next partial and marks version
		// delivered; a missing ACK disconnects so reconnect re-pushes in full.
		reply, err := sess.Read(15 * time.Second)
		if err != nil {
			log.Printf("[%s] no image ACK after push: %v", remote, err)
			return
		}
		if _, ok := reply.(pv3.ImageAck); ok {
			lastDisplayed = packed
			s.store.MarkSent(version)
			log.Printf("[%s] image ACK received", remote)
		} else {
			log.Printf("[%s] post-push: expected image ACK, got %T", remote, reply)
		}
	}
}

// encodeFor encodes packed for panel and device id: a partial update when a
// confirmed baseline exists and the dirty rectangle qualifies, otherwise a
// full frame.
func encodeFor(panel pv3.Panel, prev, packed []byte, id pv3.UUID) (frame []byte, mode string) {
	if prev != nil {
		if p, ok := panel.EncodePartial(prev, packed, id); ok {
			return p, "partial"
		}
	}
	return panel.EncodeFrame(packed, id), "full"
}
