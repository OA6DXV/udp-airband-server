package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeAndOverrides(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "server.conf")
	const sample = "[web]\nport = 9100 # keep\nbase_path='/local/radio'\n[admin]\nenabled = false\n[compressed]\ncodec = legacy\n"
	if err := os.WriteFile(file, []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	a := Parse([]string{"-D", "--server-conf", file, "--webserver", "9101", "--http=9102", "--data-dir", dir, "--sqlite-file", "db/test.sqlite", "--log-colors=false"})
	c, err := Load(a, true)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Changed || !c.Admin || c.AdminPort != 9101 || c.Port != 9102 || c.Base != "/local/radio/" || c.Colors || !c.Timestamps || c.SQLite != filepath.Join(dir, "db/test.sqlite") {
		t.Fatalf("%+v", c)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"port = 9100 # keep", "[web]", "[admin]", "codec = legacy", "session_idle_seconds = 1800"} {
		if strings.Count(string(data), part) != 1 {
			t.Fatalf("not preserved: %s", part)
		}
	}
	c, err = Load(Args{"server-config": file}, true)
	if err != nil || c.Changed || c.Admin || c.Port != 9100 {
		t.Fatal("non-idempotent config", err)
	}
}
func TestInvalidSettings(t *testing.T) {
	for _, change := range [][2]string{{"base_path = /", "base_path = /x/<tag>"}, {"port = 8585", "port = 0"}, {"ipv6_anonymize = /48", "ipv6_anonymize = /64"}, {"provider = ipwhois", "provider = invalid"}, {"timeout_ms = 1500", "timeout_ms = 0"}} {
		file := filepath.Join(t.TempDir(), "server.conf")
		if err := os.WriteFile(file, []byte(strings.Replace(Default, change[0], change[1], 1)), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(Args{"server-config": file}, true); err == nil {
			t.Fatal("accepted", change)
		}
	}
}
func TestFirstStart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "server.conf")
	a := Args{"server-config": file}
	c, err := Load(a, true)
	if err != nil || !c.Changed || c.Port != 8585 || c.AdminHost != "127.0.0.1" || !c.Admin || c.Secure || c.Base != "/" {
		t.Fatal(c, err)
	}
	if next, err := Load(a, true); err != nil || next.Changed {
		t.Fatal(next, err)
	}
}
