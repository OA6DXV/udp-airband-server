package storage

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPrivacyAndProxy(t *testing.T) {
	for input, want := range map[string]string{
		"8.8.8.8":              "8.8.8.0",
		"8.8.8.8:9011":         "8.8.8.0",
		"2001:4860:4860::8888": "2001:4860:4860::",
		"2001:4860::1":         "2001:4860:0::",
		"::ffff:192.168.1.45":  "192.168.1.45",
		"[fe80::1%eth0]:543":   "fe80::1",
		"100.66.55.22":         "100.66.55.22",
		"invalid":              "",
	} {
		if got := SafeAddress(input); got != want {
			t.Errorf("%s -> %s", input, got)
		}
	}
	if _, err := NewProxyTrust("0.0.0.0/0"); err == nil {
		t.Error("trusted all")
	}
	p, err := NewProxyTrust("10.4.0.0/16,::1")
	must(t, err)
	req := httptest.NewRequest("GET", "http://localhost:8584/", nil)
	req.Header.Set("X-Forwarded-Proto", "https,http")
	req.Header.Set("X-Forwarded-Host", "admin.local, ignored")
	req.Header.Set("X-Forwarded-For", "192.168.1.1, 10.4.1.2")
	req.RemoteAddr = "10.5.0.1:9900"
	if got := p.Resolve(req); got.Secure || got.Origin != "http://localhost:8584" || got.ClientAddress != "10.5.0.1" {
		t.Fatalf("untrusted headers: %+v", got)
	}
	req.RemoteAddr = "[::ffff:10.4.5.1]:9900"
	if got := p.Resolve(req); !got.Secure || got.Origin != "https://admin.local" || got.ClientAddress != "192.168.1.1" {
		t.Fatalf("trusted proxy: %+v", got)
	}
	req.Header.Set("CF-Connecting-IP", "8.8.8.8")
	if RemoteAddress(req) != "8.8.8.8" {
		t.Error("public forwarded IP")
	}
	if p.Resolve(req).ClientAddress != "192.168.1.1" {
		t.Error("public header changed admin trust")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func waitGeo(t *testing.T, s *Store) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.geo.mu.Lock()
		n := len(s.geo.requests)
		s.geo.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("geo lookup failed to finish")
}

func TestLookupAndStats(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "geo.sqlite"))
	s.ConfigureGeo(false, time.Hour, time.Second)
	var requests atomic.Int32
	s.geo.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		if r.URL.Host != "ipwho.is" || r.URL.Path != "/8.8.8.42" {
			t.Errorf("unexpected request %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true,"city":"Cusco","country_code":"pe","country":"Peru"}`))}, nil
	})
	s.Observe("10.0.0.1")
	s.Observe("8.8.8.42")
	waitGeo(t, s)
	if requests.Load() != 0 {
		t.Fatal("geo disabled")
	}
	s.ConfigureGeo(true, time.Hour, time.Second)
	s.Observe("10.0.0.1")
	for range 15 {
		s.Observe("8.8.8.42")
	}
	waitGeo(t, s)
	s.Observe("8.8.8.72")
	waitGeo(t, s)
	if n := requests.Load(); n != 1 {
		t.Fatalf("requests: %d", n)
	}
	var stored int
	must(t, s.DB.QueryRow("SELECT COUNT(*) FROM geo_cache WHERE anonymized_ip IN ('8.8.8.0','10.0.0.1')").Scan(&stored))
	if stored != 2 {
		t.Fatal("geo cache did not anonymize public IPs")
	}
	active := []string{"8.8.8.0", "8.8.8.0", "10.0.0.1"}
	live := s.GeoStats("live", active)
	if live["totalActiveListeners"] != 3 || live["totalListeners"] != 2 || live["unlocatedListeners"] != 1 {
		t.Errorf("live counts: %v", live)
	}
	countries := live["countries"].([]*countryStat)
	if len(countries) != 1 || countries[0].Code != "PE" || countries[0].TopCities[0] != (cityStat{"Cusco", 2}) {
		t.Errorf("live results: %v", countries)
	}
	data, err := json.Marshal(live)
	must(t, err)
	if strings.Contains(string(data), "8.8.8") || strings.Contains(string(data), "10.0.0") {
		t.Fatal("address leak")
	}
	if s.GeoStats("history", nil)["totalListeners"] != 1 {
		t.Error("history should count networks")
	}
	s.ConfigureGeo(true, time.Nanosecond, time.Second)
	s.Observe("8.8.8.42")
	waitGeo(t, s)
	if requests.Load() != 2 {
		t.Fatal("expired lookup not refreshed")
	}
}

func TestRateLimit(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "test.sqlite"))
	s.ConfigureGeo(true, time.Hour, time.Second)
	var requests atomic.Int32
	s.geo.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{StatusCode: 429, Body: http.NoBody}, nil
	})
	s.Observe("8.8.8.8")
	waitGeo(t, s)
	s.Observe("1.1.1.1")
	waitGeo(t, s)
	if requests.Load() != 1 {
		t.Fatal("rate limit ignored")
	}
}

func TestGeoTopCities(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "stats.sqlite"))
	for i, city := range []string{"Zaragoza", "Madrid", "Ávila", "Vigo", "Vigo"} {
		_, err := s.DB.Exec(putGeo, string(rune('a'+i)), "ES", "Spain", city, 100, "ipwhois")
		must(t, err)
	}
	countries := s.GeoStats("history", nil)["countries"].([]*countryStat)
	got := countries[0].TopCities
	if len(got) != 3 || got[0].City != "Vigo" || got[1].City != "Ávila" || got[2].City != "Madrid" {
		t.Fatalf("wrong top cities: %+v", got)
	}
}
