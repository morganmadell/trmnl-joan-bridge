// trmnl-joan-bridge: standalone PV3 server for Joan e-ink displays.
//
// Wires together three reusable packages:
//   - pv3:   Visionect PV3 wire protocol and hardware Panel codecs
//   - joan:  device-facing TCP server, heartbeat loop, frame store, traffic capture
//   - trmnl: TRMNL BYOS /api/display polling client and telemetry headers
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
	"context"
	"flag"
	"log"
	"os"
	"strings"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/joan"
	"github.com/mrfyda/trmnl-joan-bridge/pv3"
	"github.com/mrfyda/trmnl-joan-bridge/trmnl"
)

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

	var client *trmnl.Client
	srv := joan.New(joan.Config{
		Panel:      panel,
		CaptureDir: *captureDir,
		OnHello: func(h pv3.Hello) {
			if h.Telemetry != nil {
				client.UpdateTelemetry(*h.Telemetry)
			}
		},
		OnTouch: func(t pv3.Touch) {
			if _, err := client.Refresh(); err != nil {
				log.Printf("touch refresh failed: %v", err)
			}
		},
	})
	client = trmnl.New(trmnl.Config{
		Server:   *trmnlServer,
		DeviceID: *deviceID,
		Token:    *accessToken,
		Fallback: *refresh,
		Width:    panel.W,
		Height:   panel.H,
		OnImage:  srv.SetImage,
	})

	log.Printf("model %s (%d×%d); polling TRMNL at %s (device %s)", panel.Name, panel.W, panel.H, *trmnlServer, *deviceID)
	for {
		updated, err := client.Refresh()
		if err != nil {
			log.Printf("initial TRMNL fetch failed: %v — retrying in 5s", err)
			time.Sleep(5 * time.Second)
			continue
		}
		if !updated {
			log.Printf("TRMNL has no image for this device yet — retrying in 10s")
			time.Sleep(10 * time.Second)
			continue
		}
		log.Printf("initial image ready")
		break
	}
	go client.Run(context.Background())

	if err := srv.ListenAndServe(*addr); err != nil {
		log.Fatalf("serve %s: %v", *addr, err)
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
