package config

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"strings"
	"time"
)

func GenerateCert(c Config, public bool) error {
	const keyPath = "certs/admin.key"
	const certPath = "certs/admin.crt"
	if err := os.MkdirAll("certs", 0700); err != nil {
		return err
	}
	_, k := os.Stat(keyPath)
	_, b := os.Stat(certPath)
	if os.IsNotExist(k) && os.IsNotExist(b) {
		private, err := rsa.GenerateKey(rand.Reader, 4096)
		if err != nil {
			return err
		}
		serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
		if err != nil {
			return err
		}
		now := time.Now()
		template := x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "udp-airband-admin"},
			DNSNames: []string{"udp-airband-admin", "localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
			NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(1, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, &template, &template, &private.PublicKey, private)
		if err != nil {
			return err
		}
		if err = Save(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(private)})); err != nil {
			return err
		}
		if err = Save(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})); err != nil {
			return err
		}
	} else if k != nil || b != nil {
		return errors.New("incomplete certificate pair in certs, refusing to overwrite")
	}
	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		return err
	}
	settings := map[string]string{"admin.secure": "true"}
	if c.AdminKey == "" {
		settings["admin.key"] = keyPath
	}
	if c.AdminCert == "" {
		settings["admin.cert"] = certPath
	}
	if public {
		settings["ssl.enabled"] = "true"
		if c.Key == "" {
			settings["ssl.key"] = keyPath
		}
		if c.Cert == "" {
			settings["ssl.cert"] = certPath
		}
	}
	data, err := os.ReadFile(c.Path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	var prefix string
	for i, line := range lines {
		if s := section(line); s != "" {
			prefix = s + "."
			continue
		}
		if field, _, ok := strings.Cut(clean(line), "="); ok {
			if val, found := settings[prefix+key(field)]; found {
				lines[i] = strings.TrimSpace(field) + " = " + val
			}
		}
	}
	return Save(c.Path, []byte(strings.Join(lines, "\n")))
}
