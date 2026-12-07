// trmnl-joan-bridge: standalone PV3 server for Joan e-ink displays.
//
// Polls a TRMNL server for the current image and serves it to Joan over
// TCP:11112. The PV3 wire protocol lives in package pv3 and the device TCP
// server/session loop lives in package joan.
//
// Configuration (env vars; flags override):
//
//	TRMNL_SERVER      TRMNL base URL (e.g. http://192.168.1.210:2300)
//	DEVICE_ID         Joan MAC address uppercase (e.g. 42:00:28:00:0D:51)
//	ACCESS_TOKEN      TRMNL device access token
//	REFRESH_INTERVAL  Fallback re-fetch interval if TRMNL omits refresh_rate (default: 60s)
//	LISTEN_ADDR       TCP address to bind (default: :11112)
//	MODEL             Panel model (default: joan6)
//	CAPTURE_DIR       If set, write a hex-dump capture of every panel connection here
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/joan"
	"github.com/mrfyda/trmnl-joan-bridge/pv3"
)

var httpClient = &http.Client{Timeout: 30 * time.Second}

func main() {
	trmnlServer := flag.String("trmnl-server", env("TRMNL_SERVER", ""), "TRMNL base URL (e.g. http://192.168.1.210:2300)")
	deviceID := flag.String("device-id", env("DEVICE_ID", ""), "Joan MAC address uppercase (e.g. 42:00:28:00:0D:51)")
	accessToken := flag.String("access-token", env("ACCESS_TOKEN", ""), "TRMNL device access token")
	refresh := flag.Duration("refresh", envDuration("REFRESH_INTERVAL", 60*time.Second), "Fallback refresh interval when TRMNL omits refresh_rate")
	addr := flag.String("addr", env("LISTEN_ADDR", ":11112"), "TCP listen address")
	model := flag.String("model", env("MODEL", pv3.Panels[0].Name), "Panel model: "+panelNames())
	captureDir := flag.String("capture-dir", env("CAPTURE_DIR", ""), "Write a hex-dump capture of every device connection to this directory")
	flag.Parse()

	if *trmnlServer == "" || *deviceID == "" || *accessToken == "" {
		log.Fatal("required: -trmnl-server, -device-id, -access-token")
	}
	panel, ok := pv3.PanelByName(*model)
	if !ok {
		log.Fatalf("unknown model %q (known: %s)", *model, panelNames())
	}
	if *captureDir != "" {
		if err := os.MkdirAll(*captureDir, 0o755); err != nil {
			log.Fatalf("capture dir %s: %v", *captureDir, err)
		}
		log.Printf("capturing device traffic to %s", *captureDir)
	}

	st := &deviceStatus{}
	var (
		tc  *trmnlClient
		srv *joan.Server
	)
	srv = joan.New(joan.Config{
		Panel:      panel,
		CaptureDir: *captureDir,
		OnHello: func(h pv3.Hello) {
			if h.Telemetry != nil {
				st.update(*h.Telemetry)
			}
		},
		OnTouch: func(t pv3.Touch) {
			if err := tc.refresh(srv); err != nil {
				log.Printf("touch refresh failed: %v", err)
			}
		},
	})
	tc = &trmnlClient{
		server:   *trmnlServer,
		deviceID: *deviceID,
		token:    *accessToken,
		fallback: *refresh,
		status:   st,
		panel:    panel,
	}

	log.Printf("model %s (%d×%d); polling TRMNL at %s (device %s)", panel.Name, panel.W, panel.H, *trmnlServer, *deviceID)
	for {
		if err := tc.refresh(srv); err != nil {
			log.Printf("initial TRMNL fetch failed: %v — retrying in 5s", err)
			time.Sleep(5 * time.Second)
			continue
		}
		if packed, _, _ := srv.FrameStore().Load(); len(packed) == 0 {
			log.Printf("TRMNL has no image for this device yet — retrying in 10s")
			time.Sleep(10 * time.Second)
			continue
		}
		log.Printf("initial image ready")
		break
	}
	go tc.loop(srv)

	if err := srv.ListenAndServe(*addr); err != nil {
		log.Fatalf("serve %s: %v", *addr, err)
	}
}

// deviceStatus holds the latest battery/signal readings parsed from Joan's
// Status hello, for forwarding to TRMNL on the next /api/display poll.
type deviceStatus struct {
	mu         sync.Mutex
	valid      bool
	voltageMv  int
	rssiMag    int // magnitude; actual RSSI is negative (dBm)
	batteryPct int
}

// update stores the latest telemetry, dropping implausible readings so we never
// forward garbage to TRMNL — a header that fails validation makes the
// /api/display action return 404 and Joan would get no image. The ranges were
// confirmed against the device's own readout (2000–5000 mV, RSSI ≤ 120).
func (d *deviceStatus) update(t pv3.Telemetry) {
	if t.VoltageMv < 2000 || t.VoltageMv > 5000 || t.RSSIMag > 120 || t.BatteryPct > 100 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.valid, d.voltageMv, d.rssiMag, d.batteryPct = true, t.VoltageMv, t.RSSIMag, t.BatteryPct
}

// setHeaders adds the telemetry headers TRMNL expects, in its units:
// Battery-Voltage in volts, RSSI in dBm (negative), Percent-Charged 0..100.
// No-op until a plausible hello has been parsed.
func (d *deviceStatus) setHeaders(h http.Header) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.valid {
		return
	}
	h.Set("Battery-Voltage", strconv.FormatFloat(float64(d.voltageMv)/1000, 'f', 3, 64))
	h.Set("RSSI", strconv.Itoa(-d.rssiMag))
	h.Set("Percent-Charged", strconv.FormatFloat(float64(d.batteryPct), 'f', 1, 64))
}

// trmnlClient polls a TRMNL /api/display endpoint for the current image URL
// and refresh rate, then fetches the image and pushes it to the Joan server.
type trmnlClient struct {
	mu       sync.Mutex // serializes refresh (poll loop + touch handler both call it)
	server   string
	deviceID string
	token    string
	fallback time.Duration // configured poll interval when TRMNL gives no refresh_rate
	rate     atomic.Int64  // TRMNL's last refresh_rate as a time.Duration, 0 if omitted
	status   *deviceStatus
	panel    pv3.Panel
}

type displayResponse struct {
	ImageURL    string `json:"image_url"`
	RefreshRate int    `json:"refresh_rate"` // seconds; 0 means use fallback
}

// maxRefresh caps the refresh_rate TRMNL may set so a huge value neither pauses
// polling indefinitely nor overflows time.Duration.
const maxRefresh = 24 * time.Hour

func refreshRate(seconds int) time.Duration {
	switch {
	case seconds <= 0:
		return 0
	case seconds >= int(maxRefresh/time.Second):
		return maxRefresh
	}
	return time.Duration(seconds) * time.Second
}

func (tc *trmnlClient) interval() time.Duration {
	d := time.Duration(tc.rate.Load())
	if d <= 0 {
		d = tc.fallback
	}
	return max(d, time.Second)
}

func (tc *trmnlClient) refresh(srv *joan.Server) error {
	tc.mu.Lock()
	defer tc.mu.Unlock()

	req, err := http.NewRequest("GET", tc.server+"/api/display", nil)
	if err != nil {
		return err
	}
	req.Header.Set("ID", tc.deviceID)
	req.Header.Set("Access-Token", tc.token)
	req.Header.Set("Width", strconv.Itoa(tc.panel.W))
	req.Header.Set("Height", strconv.Itoa(tc.panel.H))
	req.Header.Set("Refresh-Rate", strconv.Itoa(int(tc.interval().Seconds())))
	if tc.status != nil {
		tc.status.setHeaders(req.Header)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("TRMNL returned %s", resp.Status)
	}

	var dr displayResponse
	if err := json.NewDecoder(resp.Body).Decode(&dr); err != nil {
		return err
	}
	tc.rate.Store(int64(refreshRate(dr.RefreshRate)))
	if dr.ImageURL == "" {
		return nil // no new image
	}

	imageURL := tc.rewriteHost(dr.ImageURL)
	log.Printf("TRMNL image_url=%s refresh_rate=%ds", imageURL, dr.RefreshRate)
	img, err := tc.fetchImage(imageURL)
	if err != nil {
		return err
	}
	srv.SetImage(img)
	return nil
}

func (tc *trmnlClient) rewriteHost(rawURL string) string {
	base, err := url.Parse(tc.server)
	if err != nil {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.Scheme = base.Scheme
	u.Host = base.Host
	return u.String()
}

func (tc *trmnlClient) fetchImage(url string) (image.Image, error) {
	resp, err := httpClient.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("image fetch returned %s", resp.Status)
	}
	img, _, err := image.Decode(resp.Body)
	return img, err
}

func (tc *trmnlClient) loop(srv *joan.Server) {
	for {
		time.Sleep(tc.interval())
		if err := tc.refresh(srv); err != nil {
			log.Printf("TRMNL refresh failed: %v", err)
			continue
		}
		log.Printf("frame updated")
	}
}

func panelNames() string {
	names := make([]string, len(pv3.Panels))
	for i, p := range pv3.Panels {
		names[i] = p.Name
	}
	return strings.Join(names, ", ")
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
