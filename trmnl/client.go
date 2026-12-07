// Package trmnl implements the TRMNL BYOS device polling client: polling
// /api/display, forwarding Joan device telemetry in TRMNL's header contract,
// rewriting image URLs for container networks without mDNS, and decoding images
// for a downstream display sink (such as joan.Server.SetImage).
package trmnl

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/pv3"
)

// maxRefresh caps the refresh_rate TRMNL may set so a huge value neither pauses
// polling indefinitely nor overflows time.Duration.
const maxRefresh = 24 * time.Hour

// Config configures a TRMNL polling Client.
type Config struct {
	// Server is the TRMNL base URL (e.g. http://192.168.1.210:2300).
	Server string
	// DeviceID is the panel MAC address, uppercase (TRMNL rejects lowercase).
	DeviceID string
	// Token is the TRMNL device Access-Token.
	Token string
	// Fallback is the poll interval used when TRMNL omits refresh_rate.
	// Defaults to 60s when non-positive.
	Fallback time.Duration
	// Width and Height are the panel dimensions reported to TRMNL for render
	// sizing. When zero, pv3.Joan6 dimensions are used.
	Width  int
	Height int
	// HTTPClient optionally overrides the HTTP client used for API and image
	// requests. Defaults to a client with a 30s timeout.
	HTTPClient *http.Client
	// OnImage is invoked whenever Refresh fetches a new image.
	OnImage func(image.Image)
}

// Client polls a TRMNL /api/display endpoint and delivers decoded images to
// OnImage. Safe for concurrent use (for example from a poll loop and a touch
// callback at the same time).
type Client struct {
	mu       sync.Mutex // serializes Refresh calls
	server   string
	deviceID string
	token    string
	fallback time.Duration
	width    int
	height   int
	http     *http.Client
	onImage  func(image.Image)
	rate     atomic.Int64 // TRMNL's last refresh_rate as a time.Duration, 0 if omitted
	status   deviceStatus
}

// New creates a TRMNL Client from cfg.
func New(cfg Config) *Client {
	fallback := cfg.Fallback
	if fallback <= 0 {
		fallback = 60 * time.Second
	}
	w, h := cfg.Width, cfg.Height
	if w <= 0 || h <= 0 {
		w, h = pv3.Joan6.W, pv3.Joan6.H
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		server:   strings.TrimRight(cfg.Server, "/"),
		deviceID: cfg.DeviceID,
		token:    cfg.Token,
		fallback: fallback,
		width:    w,
		height:   h,
		http:     hc,
		onImage:  cfg.OnImage,
	}
}

// UpdateTelemetry records the latest device telemetry from a Joan Hello so it
// is forwarded on subsequent /api/display polls. Implausible readings are
// dropped because TRMNL fails closed (404) on invalid headers.
func (c *Client) UpdateTelemetry(t pv3.Telemetry) {
	c.status.update(t)
}

// Interval returns the active poll cadence: TRMNL's last refresh_rate (capped
// at 24h), or the configured Fallback when omitted; always at least 1 second.
func (c *Client) Interval() time.Duration {
	d := time.Duration(c.rate.Load())
	if d <= 0 {
		d = c.fallback
	}
	return max(d, time.Second)
}

type displayResponse struct {
	ImageURL    string `json:"image_url"`
	RefreshRate int    `json:"refresh_rate"` // seconds; 0 means use fallback
}

// Refresh polls TRMNL /api/display once. When TRMNL returns an image_url, it
// downloads and decodes the image, invokes OnImage, and returns updated=true.
func (c *Client) Refresh() (updated bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	req, err := http.NewRequest("GET", c.server+"/api/display", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("ID", c.deviceID)
	req.Header.Set("Access-Token", c.token)
	req.Header.Set("Width", strconv.Itoa(c.width))
	req.Header.Set("Height", strconv.Itoa(c.height))
	req.Header.Set("Refresh-Rate", strconv.Itoa(int(c.Interval().Seconds())))
	c.status.setHeaders(req.Header)

	resp, err := c.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("TRMNL returned %s", resp.Status)
	}

	var dr displayResponse
	if err := json.NewDecoder(resp.Body).Decode(&dr); err != nil {
		return false, err
	}
	// Every response updates the cadence; omitting refresh_rate reverts to fallback.
	c.rate.Store(int64(refreshRate(dr.RefreshRate)))
	if dr.ImageURL == "" {
		return false, nil
	}

	imageURL := c.rewriteHost(dr.ImageURL)
	log.Printf("TRMNL image_url=%s refresh_rate=%ds", imageURL, dr.RefreshRate)
	img, err := c.fetchImage(imageURL)
	if err != nil {
		return false, err
	}
	if c.onImage != nil {
		c.onImage(img)
	}
	return true, nil
}

// Run polls TRMNL on Interval() until ctx is canceled.
func (c *Client) Run(ctx context.Context) {
	timer := time.NewTimer(c.Interval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if updated, err := c.Refresh(); err != nil {
				log.Printf("TRMNL refresh failed: %v", err)
			} else if updated {
				log.Printf("frame updated")
			}
			timer.Reset(c.Interval())
		}
	}
}

// rewriteHost replaces rawURL's scheme and host with those of c.server so URLs
// containing TRMNL's local hostname (e.g. umbrel.local) resolve inside
// containers lacking mDNS.
func (c *Client) rewriteHost(rawURL string) string {
	base, err := url.Parse(c.server)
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

func (c *Client) fetchImage(rawURL string) (image.Image, error) {
	resp, err := c.http.Get(rawURL)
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

func refreshRate(seconds int) time.Duration {
	switch {
	case seconds <= 0:
		return 0
	case seconds >= int(maxRefresh/time.Second):
		return maxRefresh
	}
	return time.Duration(seconds) * time.Second
}

// deviceStatus stores the latest plausible telemetry readings from Joan's
// Hello and formats them into TRMNL's HTTP header contract.
type deviceStatus struct {
	mu         sync.Mutex
	valid      bool
	voltageMv  int
	rssiMag    int
	batteryPct int
}

func (d *deviceStatus) update(t pv3.Telemetry) {
	if t.VoltageMv < 2000 || t.VoltageMv > 5000 || t.RSSIMag > 120 || t.BatteryPct > 100 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.valid, d.voltageMv, d.rssiMag, d.batteryPct = true, t.VoltageMv, t.RSSIMag, t.BatteryPct
}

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
