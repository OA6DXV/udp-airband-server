package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type geoService struct {
	mu           sync.Mutex
	enabled      bool
	ttl, timeout time.Duration
	requests     map[string]bool
	retry        map[string]time.Time
	until        time.Time
	client       *http.Client
}

type geoRecord struct {
	IP      string `json:"anonymizedIp"`
	Code    string `json:"countryCode"`
	Country string `json:"country"`
	City    string `json:"city"`
	At      int64  `json:"lookedUpAt"`
	Source  string `json:"source"`
}

const putGeo = `INSERT INTO geo_cache(anonymized_ip,country_code,country,city,looked_up_at,source)
 VALUES(?,?,?,?,?,?) ON CONFLICT(anonymized_ip) DO UPDATE SET
 country_code=excluded.country_code,country=excluded.country,city=excluded.city,
 looked_up_at=excluded.looked_up_at,source=excluded.source
 WHERE excluded.looked_up_at>=geo_cache.looked_up_at`

func (s *Store) ConfigureGeo(enabled bool, ttl, timeout time.Duration) {
	g := &s.geo
	g.mu.Lock()
	defer g.mu.Unlock()
	g.enabled, g.ttl, g.timeout = enabled, ttl, timeout
	if g.client == nil {
		g.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		g.requests = make(map[string]bool)
		g.retry = make(map[string]time.Time)
	}
}

// Observe queues at most one lookup per anonymized network. The provider
// receives the original IP, but neither logs nor SQLite contain public IPs.
func (s *Store) Observe(rawIP string) {
	ip := address(rawIP)
	if !ip.IsValid() {
		return
	}
	key := SafeAddress(rawIP)
	local := isLocal(ip)
	g := &s.geo
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if !g.enabled || s.ctx.Err() != nil || g.requests[key] || (!local && (now.Before(g.until) || now.Before(g.retry[key]))) {
		return
	}
	// Limit simultaneous external requests and cached lookups under churn.
	if len(g.requests) >= 128 {
		return
	}
	g.requests[key] = true
	ttl, timeout := g.ttl, g.timeout
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { g.mu.Lock(); delete(g.requests, key); g.mu.Unlock() }()
		s.observe(ip.String(), key, local, ttl, timeout)
	}()
}

func (s *Store) observe(ip, key string, local bool, ttl, timeout time.Duration) {
	var at int64
	var source string
	err := s.DB.QueryRow("SELECT looked_up_at,source FROM geo_cache WHERE anonymized_ip=?", key).Scan(&at, &source)
	if err == nil {
		if (local && source == "local") || (!local && time.Since(time.UnixMilli(at)) < ttl) {
			return
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.warn("geo_cache_read_failed", err)
		return
	}
	r := geoRecord{IP: key, Country: "Local IP", City: "Local IP", Source: "local"}
	if !local {
		ctx, cancel := context.WithTimeout(s.ctx, timeout)
		defer cancel()
		status, ok := s.geo.lookup(ctx, ip, &r)
		g := &s.geo
		g.mu.Lock()
		delete(g.retry, key)
		if !ok {
			now := time.Now()
			if status == http.StatusTooManyRequests {
				g.until = now.Add(15 * time.Minute)
			} else {
				if len(g.retry) >= 4096 {
					for k, until := range g.retry {
						if !now.Before(until) {
							delete(g.retry, k)
						}
					}
				}
				if len(g.retry) < 4096 {
					g.retry[key] = now.Add(5 * time.Minute)
				}
			}
		}
		g.mu.Unlock()
		if !ok {
			if status == http.StatusTooManyRequests && s.Log != nil {
				s.Log("geo_rate_limited", map[string]any{"provider": "ipwhois", "retryAfterSec": 900})
			}
			return
		}
	}
	r.At = time.Now().UnixMilli()
	_, err = s.DB.Exec(putGeo, r.IP, r.Code, r.Country, r.City, r.At, r.Source)
	s.warn("geo_cache_write_failed", err)
}

func (g *geoService) lookup(ctx context.Context, ip string, r *geoRecord) (int, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ipwho.is/"+url.PathEscape(ip)+"?fields=success%2Cmessage%2Ccountry%2Ccountry_code%2Ccity", nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("User-Agent", "udp-airband-server")
	req.Header.Set("Accept", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	if status < 200 || status >= 300 {
		return status, false
	}
	const maxBody = 64 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return status, false
	}
	var data struct {
		Success bool   `json:"success"`
		Code    string `json:"country_code"`
		Country string `json:"country"`
		City    string `json:"city"`
	}
	if err = json.Unmarshal(body, &data); err != nil || !data.Success {
		return status, false
	}
	r.Code = strings.ToUpper(strings.TrimSpace(data.Code))
	r.Country = strings.TrimSpace(data.Country)
	r.City = strings.TrimSpace(data.City)
	r.Source = "ipwhois"
	return status, r.Country != "" && r.City != ""
}

type cityStat struct {
	City      string `json:"city"`
	Listeners int    `json:"listeners"`
}

type countryStat struct {
	Code      string     `json:"code"`
	Country   string     `json:"country"`
	Listeners int        `json:"listeners"`
	TopCities []cityStat `json:"topCities"`
	cities    map[string]int
}

// GeoStats counts historic networks once, but distinct live listeners on
// the same network each count. No address or client identifier is returned.
func (s *Store) GeoStats(mode string, activeRemotes []string) map[string]any {
	live := mode == "live"
	byCode := map[string]*countryStat{}
	total := 0
	add := func(r geoRecord, n int) {
		code := strings.ToUpper(strings.TrimSpace(r.Code))
		country, city := strings.TrimSpace(r.Country), strings.TrimSpace(r.City)
		if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' || country == "" || country == "Local IP" {
			return
		}
		c := byCode[code]
		if c == nil {
			c = &countryStat{Code: code, Country: country, TopCities: []cityStat{}, cities: make(map[string]int)}
			byCode[code] = c
		}
		c.Listeners += n
		total += n
		if city != "" && city != "Local IP" {
			c.cities[city] += n
		}
	}
	if live {
		weights := map[string]int{}
		for _, remote := range activeRemotes {
			weights[SafeAddress(remote)]++
		}
		for ip, n := range weights {
			var r geoRecord
			err := s.DB.QueryRow("SELECT country_code,country,city FROM geo_cache WHERE anonymized_ip=?", ip).Scan(&r.Code, &r.Country, &r.City)
			if err == nil {
				add(r, n)
			} else if !errors.Is(err, sql.ErrNoRows) {
				s.warn("geo_cache_read_failed", err)
			}
		}
	} else {
		rows, err := s.DB.Query("SELECT country_code,country,city FROM geo_cache ORDER BY anonymized_ip")
		if err == nil {
			for rows.Next() {
				var r geoRecord
				err = rows.Scan(&r.Code, &r.Country, &r.City)
				if err != nil {
					break
				}
				add(r, 1)
			}
			rows.Close()
			if err == nil {
				err = rows.Err()
			}
		}
		s.warn("geo_cache_read_failed", err)
	}
	// Match localeCompare(name, "en") when counts tie. A collator's
	// scratch space is local to this request.
	order := collate.New(language.English)
	countries := make([]*countryStat, 0, len(byCode))
	for _, c := range byCode {
		for name, n := range c.cities {
			c.TopCities = append(c.TopCities, cityStat{name, n})
		}
		sort.Slice(c.TopCities, func(i, j int) bool {
			a, b := c.TopCities[i], c.TopCities[j]
			if a.Listeners == b.Listeners {
				return order.CompareString(a.City, b.City) < 0
			}
			return a.Listeners > b.Listeners
		})
		c.TopCities = c.TopCities[:min(3, len(c.TopCities))]
		countries = append(countries, c)
	}
	sort.Slice(countries, func(i, j int) bool {
		a, b := countries[i], countries[j]
		if a.Listeners == b.Listeners {
			if a.Country == b.Country {
				return a.Code < b.Code
			}
			return order.CompareString(a.Country, b.Country) < 0
		}
		return a.Listeners > b.Listeners
	})
	result := map[string]any{"countries": countries, "totalListeners": total}
	if live {
		result["totalActiveListeners"] = len(activeRemotes)
		result["unlocatedListeners"] = len(activeRemotes) - total
	}
	return result
}
