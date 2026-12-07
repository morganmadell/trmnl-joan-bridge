// trmnl-joan-bridge: standalone PV3 server for Joan e-ink displays.
//
// Fork note: adapted to drive the panel from a Home Assistant dashboard
// (screenshotted with a headless Chromium — see ha_client.go/ha_render.go)
// instead of TRMNL, while keeping TRMNL support available via -source=trmnl.
// See Instructions.md ("Path C") and Protocol_Bypass_Research.md in the
// parent joan_self_hosted project for the full story.
//
// Wires the upstream packages to a content source:
//   - pv3:   Visionect PV3 wire protocol and hardware Panel codecs
//   - joan:  device-facing TCP server, heartbeat loop, frame store, traffic capture
//   - trmnl: TRMNL BYOS /api/display polling client and telemetry headers
//
// Configuration (env vars; flags override):
//
//	SOURCE            "ha" (default) or "trmnl"
//	REFRESH_INTERVAL  Fallback re-render/re-fetch interval (default: 60s)
//	LISTEN_ADDR       TCP address to bind (default: :11112)
//	MODEL             Panel model (default: joan6)
//	CAPTURE_DIR       If set, write a hex-dump capture of every panel connection here
//
//	Home Assistant mode (SOURCE=ha):
//	HA_URL              Home Assistant base URL (e.g. http://10.218.10.81:8123)
//	HA_TOKEN            Long-lived access token (Profile → Security)
//	ZONES_FILE          Path to the page/tap-zone config (default: zones.json)
//	CHROMIUM_BIN        Chromium executable name/path (default: chromium)
//	RENDER_WAIT_MS      Time to let the dashboard load before screenshotting (default: 4000)
//	DEBUG_SAVE_SCREENSHOTS  If set, a directory to save the latest render to for inspection
//
//	TRMNL mode (SOURCE=trmnl):
//	TRMNL_SERVER      TRMNL base URL (e.g. http://192.168.1.210:2300)
//	DEVICE_ID         Joan MAC address uppercase (e.g. 42:00:28:00:0D:51)
//	ACCESS_TOKEN      TRMNL device access token
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/joan"
	"github.com/mrfyda/trmnl-joan-bridge/pv3"
	"github.com/mrfyda/trmnl-joan-bridge/trmnl"
)

// @brief Source of the current image and handler of panel messages.
//
// @details refresh renders or fetches one image and passes it to the server. run refreshes forever
// on a cadence. onTouch and onHello react to panel messages. haClient (default) and trmnlSource
// (source=trmnl) implement it. main picks one from -source or SOURCE.
type contentSource interface {
	refresh() (updated bool, err error)
	run()
	onTouch(t pv3.Touch)
	onHello(h pv3.Hello)
}

// @brief Program entry: choose the content source, wait for a first frame, and serve Joan connections.
//
// @details Flags default to the matching environment variables. Retries the first refresh every 5
// seconds after an error, and every 10 seconds while no image exists. Then starts the refresh loop,
// the zombie reaper, and the TCP listener (default :11112).
func main() {
	source := flag.String("source", env("SOURCE", "ha"), `content source: "ha" (Home Assistant, default) or "trmnl"`)

	// TRMNL-mode flags (only required when -source=trmnl).
	trmnlServer := flag.String("trmnl-server", env("TRMNL_SERVER", ""), "TRMNL base URL (e.g. http://192.168.1.210:2300)")
	deviceID := flag.String("device-id", env("DEVICE_ID", ""), "Joan MAC address uppercase (e.g. 42:00:28:00:0D:51)")
	accessToken := flag.String("access-token", env("ACCESS_TOKEN", ""), "TRMNL device access token")

	refresh := flag.Duration("refresh", envDuration("REFRESH_INTERVAL", 60*time.Second), "Fallback refresh interval (HA: between unprompted re-renders; TRMNL: when it omits refresh_rate)")
	addr := flag.String("addr", env("LISTEN_ADDR", ":11112"), "TCP listen address")
	model := flag.String("model", env("MODEL", pv3.Panels[0].Name), "Panel model: "+panelNames())
	captureDir := flag.String("capture-dir", env("CAPTURE_DIR", ""), "Write a hex-dump capture of every device connection to this directory")
	renderCheck := flag.String("render-check", "", "render every page in zones.json to this directory, check the layout, and exit")
	flag.Parse()

	// Exit before the listener starts, so a check can run beside the live bridge.
	if *renderCheck != "" {
		os.Exit(runRenderCheck(*renderCheck))
	}

	panel, ok := pv3.PanelByName(*model)
	if !ok {
		log.Fatalf("unknown model %q (known: %s)", *model, panelNames())
	}
	panel.Quantize = ditherFloydSteinberg
	if *captureDir != "" {
		if err := os.MkdirAll(*captureDir, 0o755); err != nil {
			log.Fatalf("capture dir %s: %v", *captureDir, err)
		}
		log.Printf("capturing device traffic to %s", *captureDir)
	}

	var src contentSource
	srv := joan.New(joan.Config{
		Panel:      panel,
		CaptureDir: *captureDir,
		OnHello:    func(h pv3.Hello) { src.onHello(h) },
		OnTouch:    func(t pv3.Touch) { src.onTouch(t) },
	})

	switch *source {
	case "ha":
		src = newHAClient(*refresh, srv.SetImage)
		log.Print("content source: Home Assistant")
	case "trmnl":
		if *trmnlServer == "" || *deviceID == "" || *accessToken == "" {
			log.Fatal("source=trmnl requires: -trmnl-server, -device-id, -access-token")
		}
		src = trmnlSource{trmnl.New(trmnl.Config{
			Server:   *trmnlServer,
			DeviceID: *deviceID,
			Token:    *accessToken,
			Fallback: *refresh,
			Width:    panel.W,
			Height:   panel.H,
			OnImage:  srv.SetImage,
		})}
		log.Printf("content source: TRMNL at %s (device %s)", *trmnlServer, *deviceID)
	default:
		log.Fatalf("unknown -source %q (want %q or %q)", *source, "ha", "trmnl")
	}
	log.Printf("model %s (%d×%d)", panel.Name, panel.W, panel.H)

	for {
		updated, err := src.refresh()
		if err != nil {
			log.Printf("initial fetch failed: %v — retrying in 5s", err)
			time.Sleep(5 * time.Second)
			continue
		}
		if !updated {
			log.Printf("no image ready yet — retrying in 10s")
			time.Sleep(10 * time.Second)
			continue
		}
		log.Printf("initial image ready")
		break
	}
	go src.run()
	go reapZombies()

	if err := srv.ListenAndServe(*addr); err != nil {
		log.Fatalf("serve %s: %v", *addr, err)
	}
}

// @brief contentSource adapter for the upstream trmnl.Client.
//
// @details A tap re-polls TRMNL, which advances its own playlist on the server. A hello forwards
// telemetry for the next poll.
type trmnlSource struct{ *trmnl.Client }

func (s trmnlSource) refresh() (bool, error) { return s.Refresh() }

func (s trmnlSource) run() { s.Run(context.Background()) }

func (s trmnlSource) onTouch(pv3.Touch) {
	if _, err := s.Refresh(); err != nil {
		log.Printf("touch refresh failed: %v", err)
	}
}

func (s trmnlSource) onHello(h pv3.Hello) {
	if h.Telemetry != nil {
		s.UpdateTelemetry(*h.Telemetry)
	}
}

// @brief List the built-in panel model names.
//
// @return The names, comma-separated, default first.
func panelNames() string {
	names := make([]string, len(pv3.Panels))
	for i, p := range pv3.Panels {
		names[i] = p.Name
	}
	return strings.Join(names, ", ")
}

// @brief Read a string environment variable.
//
// @param key Variable name.
// @param def Value to use when the variable is unset or empty.
// @return The variable or def.
func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// @brief Read a duration environment variable, for example "60s".
//
// @param key Variable name.
// @param def Value to use when the variable is unset, empty, or not a valid duration.
// @return The parsed duration or def.
func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// @brief Read an integer environment variable.
//
// @param key Variable name.
// @param def Value to use when the variable is unset, empty, or not an integer.
// @return The parsed integer or def.
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
