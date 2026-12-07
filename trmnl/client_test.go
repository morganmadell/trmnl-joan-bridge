package trmnl

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/pv3"
)

func TestDeviceStatusHeaders(t *testing.T) {
	st := &deviceStatus{}
	h := http.Header{}
	st.setHeaders(h)
	if len(h) != 0 {
		t.Fatalf("headers before any hello = %v, want none", h)
	}

	st.update(pv3.Telemetry{VoltageMv: 3676, RSSIMag: 54, BatteryPct: 20})
	st.setHeaders(h)
	for k, want := range map[string]string{
		"Battery-Voltage": "3.676",
		"Rssi":            "-54",
		"Percent-Charged": "20.0",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestDeviceStatusDropsImplausible(t *testing.T) {
	st := &deviceStatus{}
	st.update(pv3.Telemetry{VoltageMv: 1000, RSSIMag: 54, BatteryPct: 20})
	h := http.Header{}
	st.setHeaders(h)
	if len(h) != 0 {
		t.Errorf("implausible telemetry forwarded: %v", h)
	}
}

func TestRefreshHeadersHostRewriteAndImage(t *testing.T) {
	var pngBuf bytes.Buffer
	img := image.NewGray(image.Rect(0, 0, 8, 8))
	img.SetGray(0, 0, color.Gray{Y: 200})
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}

	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/display":
			gotHeaders = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			// Return an unresolvable mDNS host to exercise host rewriting.
			w.Write([]byte(`{"image_url":"http://umbrel.local:2300/img.png","refresh_rate":90}`))
		case "/img.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(pngBuf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var received image.Image
	c := New(Config{
		Server:   srv.URL,
		DeviceID: "AA:BB:CC:DD:EE:FF",
		Token:    "secret",
		Fallback: 60 * time.Second,
		Width:    758,
		Height:   1024,
		OnImage:  func(im image.Image) { received = im },
	})
	c.UpdateTelemetry(pv3.Telemetry{VoltageMv: 3900, RSSIMag: 50, BatteryPct: 80})

	updated, err := c.Refresh()
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if !updated {
		t.Fatal("updated = false, want true")
	}
	if received == nil || received.Bounds() != image.Rect(0, 0, 8, 8) {
		t.Fatalf("received image = %v, want 8x8", received)
	}
	if c.Interval() != 90*time.Second {
		t.Errorf("Interval = %v, want 90s", c.Interval())
	}
	for k, want := range map[string]string{
		"Id":              "AA:BB:CC:DD:EE:FF",
		"Access-Token":    "secret",
		"Width":           "758",
		"Height":          "1024",
		"Refresh-Rate":    "60",
		"Battery-Voltage": "3.900",
		"Rssi":            "-50",
		"Percent-Charged": "80.0",
	} {
		if got := gotHeaders.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
}

func TestRefreshRateCappingAndRace(t *testing.T) {
	if got := refreshRate(0); got != 0 {
		t.Errorf("refreshRate(0) = %v, want 0", got)
	}
	if got := refreshRate(-5); got != 0 {
		t.Errorf("refreshRate(-5) = %v, want 0", got)
	}
	if got := refreshRate(math.MaxInt); got != maxRefresh {
		t.Errorf("refreshRate(MaxInt) = %v, want %v", got, maxRefresh)
	}

	var mu sync.Mutex
	respRate := 120
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		rate := respRate
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if rate > 0 {
			w.Write([]byte(`{"image_url":"","refresh_rate":120}`))
		} else {
			w.Write([]byte(`{"image_url":""}`))
		}
	}))
	defer srv.Close()

	c := New(Config{Server: srv.URL, DeviceID: "AA:BB:CC:DD:EE:FF", Token: "tok", Fallback: 45 * time.Second})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, _ = c.Refresh()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = c.Interval()
		}
	}()
	wg.Wait()

	if got := c.Interval(); got != 120*time.Second {
		t.Fatalf("Interval after refresh_rate=120 = %v, want 120s", got)
	}

	mu.Lock()
	respRate = 0
	mu.Unlock()
	if _, err := c.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := c.Interval(); got != 45*time.Second {
		t.Fatalf("Interval after omitted refresh_rate = %v, want 45s", got)
	}
}

func TestRunRespectsContextCancellation(t *testing.T) {
	c := New(Config{Server: "http://127.0.0.1:0", Fallback: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not exit after context cancellation")
	}
}
