package main

import (
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mrfyda/trmnl-joan-bridge/joan"
	"github.com/mrfyda/trmnl-joan-bridge/pv3"
)

func TestDeviceStatusHeaders(t *testing.T) {
	st := &deviceStatus{}
	h := http.Header{}
	st.setHeaders(h) // no hello parsed yet → nothing forwarded
	if len(h) != 0 {
		t.Fatalf("headers before any hello = %v, want none", h)
	}

	st.update(pv3.Telemetry{VoltageMv: 3676, RSSIMag: 54, BatteryPct: 20})
	st.setHeaders(h)
	for k, want := range map[string]string{
		"Battery-Voltage": "3.676",
		"Rssi":            "-54", // http.Header canonicalises RSSI → Rssi
		"Percent-Charged": "20.0",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestDeviceStatusDropsImplausible(t *testing.T) {
	st := &deviceStatus{}
	st.update(pv3.Telemetry{VoltageMv: 1000, RSSIMag: 54, BatteryPct: 20}) // 1000 mV implausible
	h := http.Header{}
	st.setHeaders(h)
	if len(h) != 0 {
		t.Errorf("implausible telemetry forwarded: %v", h)
	}
}

func TestTrmnlRefreshRateAndRace(t *testing.T) {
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
	srvHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	defer srvHTTP.Close()

	tc := &trmnlClient{server: srvHTTP.URL, deviceID: "AA:BB:CC:DD:EE:FF", token: "tok", fallback: 45 * time.Second, panel: pv3.Joan6}
	jsrv := joan.New(joan.Config{Panel: pv3.Joan6})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = tc.refresh(jsrv)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = tc.interval()
		}
	}()
	wg.Wait()

	if got := tc.interval(); got != 120*time.Second {
		t.Fatalf("interval after refresh_rate=120 = %v, want 120s", got)
	}

	mu.Lock()
	respRate = 0
	mu.Unlock()
	if err := tc.refresh(jsrv); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := tc.interval(); got != 45*time.Second {
		t.Fatalf("interval after omitted refresh_rate = %v, want 45s", got)
	}
}
