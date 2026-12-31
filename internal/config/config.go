// Package config owns the existing INI file format and command-line overrides.
package config

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

//go:embed default.ini
var Default string

//go:embed help.txt
var Help string

type Args map[string]string

func Parse(argv []string) Args {
	a := Args{}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "-D" {
			a["debug"] = "true"
			continue
		}
		if arg == "-h" {
			a["help"] = "true"
			continue
		}
		if !strings.HasPrefix(arg, "--") {
			continue
		}
		k, v, explicit := strings.Cut(arg[2:], "=")
		if !explicit {
			v = "true"
			if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
				i++
				v = argv[i]
			}
		}
		a[k] = v
	}
	return a
}
func (a Args) Has(key string) bool { _, ok := a[key]; return ok }
func (a Args) First(fallback string, keys ...string) string {
	for _, k := range keys {
		if v, ok := a[k]; ok {
			return v
		}
	}
	return fallback
}

type Config struct {
	Args                                       Args
	Path, Streams, Data, SQLite, UDPHost, Base string
	Host, AdminHost, AdminFlag                 string
	Port, AdminPort, TTL, Idle                 int
	Admin, Secure, SSL                         bool
	Key, Cert, AdminKey, AdminCert             string
	Geo                                        bool
	GeoTTL, GeoTimeout                         time.Duration
	Level                                      string
	Timestamps, Colors                         bool
	Changed                                    bool
}

func truth(v string) bool {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
func num(s string) int { n, _ := strconv.Atoi(s); return n }
func key(s string) string {
	return strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(s)))
}
func clean(s string) string {
	if i := strings.IndexAny(s, "#;"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
func section(s string) string {
	s = clean(s)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return key(s[1 : len(s)-1])
	}
	return ""
}
func parseINI(source string) (map[string]string, error) {
	values := map[string]string{}
	prefix := ""
	for i, line := range strings.Split(source, "\n") {
		line = clean(line)
		if line == "" {
			continue
		}
		if name := section(line); name != "" {
			prefix = name + "."
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("invalid configuration on line %d", i+1)
		}
		v = strings.TrimSpace(v)
		if len(v) > 1 && (v[0] == '"' || v[0] == 39) && v[0] == v[len(v)-1] {
			v = v[1 : len(v)-1]
		}
		values[prefix+key(k)] = v
	}
	return values, nil
}

// Insert missing defaults at the end of their section. Keep existing values,
// comments and unrecognized settings (including pre-2.0 audio settings).
func merge(source string, current map[string]string) string {
	lines := strings.Split(strings.ReplaceAll(source, "\r\n", "\n"), "\n")
	changed := false
	for _, group := range strings.Split(strings.TrimSpace(Default), "\n\n") {
		defaults := strings.Split(group, "\n")
		name := section(defaults[0])
		var add, comments []string
		for _, line := range defaults[1:] {
			k, _, ok := strings.Cut(line, "=")
			if strings.HasPrefix(line, "#") || !ok {
				comments = append(comments, line)
				continue
			}
			if _, exists := current[name+"."+key(k)]; !exists {
				add = append(add, comments...)
				add = append(add, line)
			}
			comments = nil
		}
		if len(add) == 0 {
			continue
		}
		changed = true
		found := false
		end := len(lines)
		for i, line := range lines {
			if s := section(line); s != "" {
				if found {
					end = i
					break
				}
				found = s == name
			}
		}
		if !found {
			lines = append(lines, "", defaults[0])
			lines = append(lines, add...)
			continue
		}
		for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		lines = append(lines[:end], append(add, lines[end:]...)...)
	}
	if !changed {
		return source
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

func Save(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if info, err := os.Stat(path); err == nil {
		if err = f.Chmod(info.Mode().Perm()); err != nil {
			f.Close()
			return err
		}
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func Load(a Args, ensure bool) (Config, error) {
	c := Config{Args: a, Path: a.First("server.conf", "server-config", "server-conf")}
	b, err := os.ReadFile(c.Path)
	if err != nil && !os.IsNotExist(err) {
		return c, err
	}
	src := string(b)
	if os.IsNotExist(err) {
		src = Default
		c.Changed = true
	}
	ini, err := parseINI(src)
	if err != nil {
		return c, fmt.Errorf("%s: %w", c.Path, err)
	}
	updated := merge(src, ini)
	c.Changed = c.Changed || updated != src
	if c.Changed {
		if ensure {
			if err = Save(c.Path, []byte(updated)); err != nil {
				return c, err
			}
		}
		ini, err = parseINI(updated)
		if err != nil {
			return c, err
		}
	}
	get := func(k string, args ...string) string { return a.First(ini[key(k)], args...) }
	c.Streams = get("streams.file", "config")
	c.Data, err = filepath.Abs(a.First("data", "data-dir"))
	if err != nil {
		return c, err
	}
	c.SQLite = get("storage.sqlite_file", "sqlite-file")
	if c.SQLite == "" {
		c.SQLite = "localdb.sqlite"
	}
	if !filepath.IsAbs(c.SQLite) {
		c.SQLite = filepath.Join(c.Data, c.SQLite)
	}
	c.UDPHost = get("udp.host", "udp-host")
	c.Host = get("web.host", "http-host")
	c.Port = num(get("web.port", "http-port", "http"))
	c.Base = strings.TrimSuffix(get("web.base_path"), "/") + "/"
	c.Admin = truth(get("admin.enabled"))
	c.AdminHost = get("admin.host", "webadmin-host")
	c.AdminPort = num(get("admin.port"))
	for _, flag := range []string{"webserver", "webadmin"} {
		if a.Has(flag) {
			c.Admin = true
			c.AdminFlag = "--" + flag
			c.AdminPort = num(a[flag])
			break
		}
	}
	c.Secure = truth(get("admin.secure", "webadmin-secure"))
	c.AdminKey = get("admin.key", "webadmin-key")
	c.AdminCert = get("admin.cert", "webadmin-cert")
	c.TTL = num(get("admin.session_ttl_seconds"))
	c.Idle = num(get("admin.session_idle_seconds"))
	c.SSL = truth(get("ssl.enabled", "ssl-enabled", "tls-enabled"))
	c.Key = get("ssl.key", "tls-key", "https-key")
	c.Cert = get("ssl.cert", "tls-cert", "https-cert")
	c.Level = strings.ToLower(get("logging.level", "log-level"))
	c.Timestamps = truth(get("logging.timestamps", "log-timestamps"))
	c.Colors = truth(get("logging.colors", "log-colors"))
	if a.Has("debug") {
		c.Level = "debug"
		c.Timestamps = truth(a.First("true", "log-timestamps"))
		c.Colors = truth(a.First("true", "log-colors"))
	}
	c.Geo = truth(get("geo.enabled"))
	days, _ := strconv.ParseFloat(get("geo.cache_ttl_days"), 64)
	c.GeoTTL = time.Duration(days * float64(24*time.Hour))
	c.GeoTimeout = time.Duration(num(get("geo.timeout_ms"))) * time.Millisecond
	if !ensure {
		return c, nil
	}
	switch {
	case !regexp.MustCompile("^/([A-Za-z0-9_-]+/)*$").MatchString(c.Base):
		return c, errors.New("web.base_path must be / or a URL path such as /opus/")
	case c.Port < 1 || c.Port > 65535:
		return c, errors.New("--http-port must be a valid port")
	case c.Admin && (c.AdminPort < 1 || c.AdminPort > 65535):
		return c, fmt.Errorf("%s [admin].port must be a valid port", c.AdminFlag)
	case !strings.EqualFold(get("geo.provider"), "ipwhois"):
		return c, errors.New("[geo].provider must be ipwhois")
	case c.GeoTTL < 24*time.Hour:
		return c, errors.New("[geo].cache_ttl_days must be at least 1")
	case c.GeoTimeout < 100*time.Millisecond || c.GeoTimeout > 30*time.Second:
		return c, errors.New("[geo].timeout_ms must be between 100 and 30000")
	case get("geo.ipv4_anonymize") != "/24" || get("geo.ipv6_anonymize") != "/48":
		return c, errors.New("[geo] requires /24 and /48 anonymization")
	}
	return c, nil
}
