package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OA6DXV/udp-airband-server/internal/admin"
	"github.com/OA6DXV/udp-airband-server/internal/config"
	"github.com/OA6DXV/udp-airband-server/internal/storage"
	"golang.org/x/term"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR fatal", err)
		os.Exit(1)
	}
}

func confirm(question string) bool {
	if !term.IsTerminal(0) || !term.IsTerminal(1) {
		return false
	}
	fmt.Print(question, " [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

func run(argv []string) error {
	args := config.Parse(argv)
	if args.Has("version") {
		fmt.Println(version)
		return nil
	}
	if args.Has("help") {
		fmt.Printf("UDP Airband Server %s\n%s", version, config.Help)
		return nil
	}
	if args.Has("storage-backend") {
		return errors.New("--storage-backend was removed in 1.8, runtime persistence uses SQLite")
	}
	account := args.Has("createuser") || args.Has("modifyuser") || args.Has("deleteuser") || args.Has("listusers") || args.Has("admin-setup")
	c, err := config.Load(args, !account && !args.Has("export-stream-layout"))
	if err != nil {
		return err
	}
	logging = c
	if args.Has("export-stream-layout") {
		result, err := storage.ExportLayout(c.Streams, c.SQLite, func(b []byte) error { _, err := parseCatalog(b, c.UDPHost); return err })
		if err != nil {
			return err
		}
		fmt.Println(jsonText(result))
		return nil
	}
	if account {
		db, err := storage.Open(c.SQLite)
		if err != nil {
			return err
		}
		defer db.Close()
		if args.Has("admin-setup") {
			return admin.Setup(db.DB, c.SQLite)
		}
		return admin.Manage(db.DB, argv)
	}
	if args.Has("generate-cert") {
		public := confirm("Also enable HTTPS for the public player?")
		if err := config.GenerateCert(c, public); err != nil {
			return err
		}
		fmt.Println("Web Admin certificate ready in certs/admin.crt and certs/admin.key")
		return nil
	}
	if v := args["migrate"]; args.Has("migrate") {
		if v != "true" && !strings.EqualFold(v, "sqlite") {
			return errors.New("--migrate only supports JSON to SQLite")
		}
		if !confirm("Merge legacy JSON into " + c.SQLite + " and archive originals?") {
			return errors.New("migration cancelled, interactive confirmation required")
		}
		result, err := storage.Migrate(c.Data, c.SQLite)
		if err != nil {
			return err
		}
		fmt.Println("storage_migration_summary", jsonText(result))
		return nil
	}
	inspection, err := storage.InspectLegacy(c.Data, c.SQLite)
	if err != nil {
		return err
	}
	db, err := storage.Open(c.SQLite)
	if err != nil {
		return err
	}
	defer db.Close()
	db.Log = func(event string, fields object) { logFields("warn", event, fields) }
	db.ConfigureGeo(c.Geo, c.GeoTTL, c.GeoTimeout)
	switch inspection.Action {
	case "archive":
		backup, err := storage.Archive(c.Data, inspection.Files)
		if err != nil {
			return err
		}
		logf("warn", "Legacy JSON runtime data was detected and archived at %s", backup)
	case "migrate":
		logf("warn", "Legacy JSON runtime data was detected. Run udp-airband-server --migrate to merge into %s.", c.SQLite)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	publicTLS, err := loadTLS(c.SSL, c.Cert, c.Key, "public")
	if err != nil {
		return err
	}
	c.SSL = publicTLS != nil
	var adminTLS *tls.Config
	if c.Admin {
		adminTLS, err = loadTLS(c.Secure, c.AdminCert, c.AdminKey, "admin")
		if err != nil {
			return err
		}
	}
	s := &server{cfg: c, db: db}
	var handler *admin.Handler
	if !c.Changed {
		s, err = newServer(c, db)
		if err != nil {
			return err
		}
		defer s.close()
	}
	if c.Admin {
		handler, err = admin.New(admin.Options{
			DB: db.DB, Assets: files, Version: version, InstanceID: s.id, DataDir: c.Data, Secure: c.Secure, SessionTTL: c.TTL, SessionIdle: c.Idle,
			State: s.state, Geo: s.geo, Snapshot: s.snapshot, Replace: s.replace, Reload: s.reload, Restart: cancel,
			Log: func(format string, a ...any) { logf("info", format, a...) },
		})
		if err != nil {
			return err
		}
		defer handler.Close()
	}
	if c.Changed {
		fmt.Fprintf(os.Stderr, "Generated or updated %s. Review it and start the server again.\n", c.Path)
		return nil
	}
	return s.serve(ctx, handler, publicTLS, adminTLS)
}

func loadTLS(enabled bool, cert, key, service string) (*tls.Config, error) {
	if !enabled {
		return nil, nil
	}
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		if cert == "" || key == "" || os.IsNotExist(err) {
			logf("warn", "ssl_fallback_http service=%s no certificate loaded, use HTTPS reverse proxy", service)
			return nil, nil
		}
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, nil
}

func (s *server) serve(ctx context.Context, handler *admin.Handler, publicTLS, adminTLS *tls.Config) error {
	c := s.cfg
	failures := make(chan error, 2)
	var servers []*http.Server
	defer func() {
		deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, srv := range servers {
			if srv.Shutdown(deadline) != nil {
				srv.Close()
			}
		}
	}()
	start := func(name, host string, port int, h http.Handler, secure *tls.Config) error {
		address := net.JoinHostPort(host, strconv.Itoa(port))
		l, err := net.Listen("tcp", address)
		if err != nil {
			return err
		}
		scheme := "http"
		if secure != nil {
			l = tls.NewListener(l, secure)
			scheme = "https"
		}
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 65 * time.Second, MaxHeaderBytes: 65536}
		servers = append(servers, srv)
		go func() { failures <- srv.Serve(l) }()
		logf("info", "Web %s: %s://%s/", name, scheme, address)
		return nil
	}
	for _, t := range s.streams {
		logf("info", "Stream: %s ( %s:%d ) -> /%s (%s) %s @ %d Hz", t.Name, t.Host, t.Port, t.Name, t.Label, t.mode(), t.Rate)
	}
	if handler != nil {
		if handler.SetupRequired() {
			logf("warn", "No administrator account exists yet. Run udp-airband-server --createuser USER")
		}
		if !c.Secure {
			logf("warn", "Web Admin secure mode is disabled. ALTCHA is disabled.")
		}
		if !net.ParseIP(c.AdminHost).IsLoopback() && c.AdminHost != "localhost" {
			logf("warn", "webadmin_exposed host=%s", c.AdminHost)
		}
		if c.AdminFlag != "" || c.Args.Has("webadmin-host") {
			source := c.AdminFlag
			var fields []string
			if source != "" {
				fields = append(fields, "admin.enabled", "admin.port")
			} else {
				source = "--webadmin-host"
			}
			if c.Args.Has("webadmin-host") {
				fields = append(fields, "admin.host")
			}
			logf("info", "webadmin_config_override source=%s priority=command-line overridden=%q", source, strings.Join(fields, ","))
		}
		if err := start("admin", c.AdminHost, c.AdminPort, handler, adminTLS); err != nil {
			return err
		}
	}
	if err := start("player", c.Host, c.Port, s, publicTLS); err != nil {
		return err
	}
	logf("info", "Audio profiles: RAW / Normal (ADPCM) / Low Data (Opus), via AudioWorklet")
	logf("info", "startup version=%s backend=go webAdminEnabled=%t runtimeMode=%s storageBackend=sqlite storagePath=%q geoEnabled=%t", version, c.Admin, runtimeMode(), c.SQLite, c.Geo)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			logf("info", "shutdown")
			return nil
		case err := <-failures:
			return err
		case now := <-ticker.C:
			s.tick(now, n)
		}
	}
}
