# UDP Airband Server v3.1
[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/OA6DXV/udp-airband-server)

[Documento en espanol aqui](README.es.md)

UDP Airband Server is a Go server for listening to one or more [RTLSDR-Airband](https://github.com/rtl-airband/RTLSDR-Airband) UDP audio outputs from a browser.

RTLSDR-Airband is an open-source airband receiver and streaming daemon. It uses SDR receivers to demodulate analog AM/NFM voice channels, commonly aviation frequencies, and can send each received channel to several outputs such as Icecast, PulseAudio, files, or raw UDP audio. See the [RTLSDR-Airband project](https://github.com/rtl-airband/RTLSDR-Airband) and its [UDP output documentation](https://github.com/rtl-airband/RTLSDR-Airband/wiki/Configuring-UDP-outputs) for the upstream receiver side.

This project sits after RTLSDR-Airband. RTLSDR-Airband receives and demodulates the radio signal, then sends raw audio samples by UDP. UDP Airband Server receives those UDP packets, tracks stream state, and exposes a browser player with listener counts, last transmission time, waveform, level meter, uncompressed playback, and a low-bandwidth compressed mode.

The goal is a simple private web listener for local or remote airband feeds: run RTLSDR-Airband near the antenna, send each channel as UDP audio to this server, then open the web page from a phone, tablet, or desktop browser.

## What Is UDP Audio?

RTLSDR-Airband `udp_stream` sends audio samples directly over UDP/IP. There is no playlist, media container, metadata protocol, or reconnect negotiation in the UDP stream itself. It is just raw PCM sample data sent to an IP address and port.

For this server, each UDP stream is expected to be 32-bit little-endian floating-point PCM:

- Mono: `L L L ...`
- Stereo: interleaved `L R L R ...`
- Sample rate: usually `8000 Hz`, or `16000 Hz` when RTLSDR-Airband was built with NFM support

The useful part of this approach is latency and simplicity. RTLSDR-Airband can keep using its native UDP output, while this server handles the browser-specific work: WebSockets, compressed audio framing, status display, language selection, active users, and web UI.

## Installation

### Linux binaries

Choose the package for the operating system. On Debian and Raspberry Pi OS, check `dpkg --print-architecture`, even with a 64-bit kernel.

| System | Package |
|---|---|
| 64-bit PC or VPS | `amd64` |
| 64-bit ARM | `arm64` |
| 32-bit ARM hard float, ARMv7 or later | `armhf` |

Packages are built on Debian 12 and require matching glibc and `libopus0`. ARMv6 is outside the ARMHF target. Download your archive and `SHA256SUMS` from the build artifacts. In a new directory run

```bash
sudo apt install libopus0
arch=$(dpkg --print-architecture)
name=udp-airband-server-v3.1-linux-$arch
sha256sum --ignore-missing -c SHA256SUMS
tar -xzf "$name.tar.gz"
cd "$name"
./bin/udp-airband-server --version
cp -n streams.example.json streams.json
./bin/udp-airband-server
```

Before upgrading from v2.0, stop the service and back up `server.conf`, `streams.json` and `data/`. Keep their paths, owner and permissions. Replace the Node.js command in the service with the binary path. Run one instance per database and set of ports.

### Build from source

Use Go 1.25 or newer, CGO and a C compiler. From the project root run

```bash
sudo apt install build-essential libopus0
make build
cp -n streams.example.json streams.json
./bin/udp-airband-server
```

Review `server.conf` and `streams.json` after the first run. The process exits after creating or updating the configuration. For local tests, use `127.0.0.1` for UDP, web and admin hosts, including explicit addresses on individual streams. Run the executable again.

The binary embeds SQLite, the player, AudioWorklets, Web Admin and ALTCHA. To run it on a compatible Linux host, install `libopus0` and copy the binary. Use the same working directory or specify `--server-config`, `--config` and `--data-dir`. Relative paths start in the working directory by default. SQLite paths are relative to the data directory. Stop the previous server before reusing its ports or files.

`make test` runs Go tests. `make verify` adds the race detector and browser and integration tests with Node.js 22.13 or later. The server runs without Node.js or npm. To cross-build all three packages on Debian 12 AMD64, install the dependencies from the `linux` job in [.github/workflows/test.yml](.github/workflows/test.yml) and run `make release`. Archives and SHA-256 checksums appear in `dist/`.

## Server Configuration

`server.conf` controls how this web server listens and where it loads the stream list from. If the file is missing, the server generates it from an internal default template at startup:

```conf
[udp]
host = 0.0.0.0

[web]
host = 0.0.0.0
port = 8585

[admin]
host = 127.0.0.1
port = 8584
enabled = true
secure = false
key =
cert =

[streams]
file = streams.json

[storage]
sqlite_file = localdb.sqlite

[geo]
enabled = true
provider = ipwhois
key =
cache_ttl_days = 30
timeout_ms = 1500
ipv4_anonymize = /24
ipv6_anonymize = /48

[logging]
level = info
timestamps = false
colors = false

[ssl]
enabled = false
key =
cert =

```

Important fields:

- `[udp].host`: default UDP bind address used by streams that do not define their own `udpHost`.
- `[web].host` and `[web].port`: bind address and port for the browser interface. The same port is used for HTTP or HTTPS depending on `[ssl]`.
- `[admin].enabled`: enables the separate Web Admin server. It is `true` by default and binds to loopback unless you change `[admin].host`.
- `[admin].secure`: when `true`, Web Admin runs over HTTPS using `[admin].key` and `[admin].cert`, and ALTCHA challenges remain enabled. When `false`, Web Admin runs over HTTP and ALTCHA is disabled because browsers require HTTPS or localhost for that challenge. Rate limits remain active, but brute-force protection is reduced.
- `[admin].host` and `[admin].port`: bind address and port for Web Admin. Keep the default loopback host unless access is protected by an SSH tunnel or authenticated reverse proxy.
- `[streams].file`: JSON file that defines the feeds.
- `[storage].sqlite_file`: SQLite database path. Relative paths are resolved inside the runtime data directory (`data/` by default).
- `[geo].enabled`: enables server-side IP geolocation through ipwhois. It is enabled by default and keeps public IPs anonymized before storage.
- `[geo].key`: reserved for future geolocation providers that require an API key. ipwhois does not require one, so this can remain empty.
- `[geo].cache_ttl_days`: rechecks public network locations after 30 days by default.
- `[geo].timeout_ms`: maximum time allowed for a geolocation request. Lookups never block a listener connection.
- `[geo].ipv4_anonymize` and `[geo].ipv6_anonymize`: document the enforced `/24` and `/48` public-IP anonymization policies.
- `[logging].level`: service-friendly logging level. Supported values are `off`, `error`, `warn`, `info`, and `debug`. The default is `info`.
- `[logging].timestamps`: set to `true` to prepend ISO timestamps. With `systemd`, this can usually stay `false` because `journalctl` already adds timestamps.
- `[logging].colors`: set to `true` to color terminal logs. Keep it `false` for normal `systemd` service logs.
- `[ssl]`: optional HTTPS mode for the same `[web]` host and port. Enable it and provide valid `key` and `cert` paths when you want the Go server to serve TLS directly. If SSL is enabled but the certificate paths are missing or invalid, the server logs a warning and falls back to HTTP on the same port.

Runtime metrics, Last Heard, geolocation and Web Admin authentication use embedded SQLite at `data/localdb.sqlite` by default. Stream definitions, order and sections live in `streams.json`. SQLite and libopus are required even with `[admin].enabled = false`.

If an upgrade detects legacy `data/user-history.json`, `data/last-heard.json`, or `data/geo-cache.json` files, startup prints a migration warning. Stop the server and run:

```bash
./bin/udp-airband-server --migrate
```

Migration is one-way from JSON to SQLite. It asks for `Y/N` confirmation, merges legacy records into the SQLite database, and moves the source JSON files into a timestamped `data/legacy-json-backups/` directory. SQLite-to-JSON migration is no longer supported.

### Optional Geolocation And Privacy

When `[geo].enabled = true`, the server can use [ipwhois](https://ipwhois.io/) to cache only the country and city returned for a listener network. Country and city are stored exactly as returned by the provider and are not translated.

The complete public IP is used only in memory for the outgoing lookup and is never written to JSON, SQLite, or application logs. Before persistence, IPv4 addresses are reduced to a `/24` network (`8.8.8.45` becomes `8.8.8.0`) and IPv6 addresses to `/48`. Cached results avoid repeated requests and are refreshed after 30 days. If a refresh fails, the previous cached location remains available.

Private, loopback, link-local, and other non-public addresses are never sent to ipwhois. They are stored as-is with `Local IP` for both country and city. Geolocation is best-effort: timeouts, provider errors, or rate limits never delay or reject an audio connection.

`streams.json` defines the actual feeds:

```json
{
  "streams": [
    {
      "name": "tower",
      "label": "Tower 118.100",
      "udpPort": 8686,
      "sampleRate": 8000,
      "channels": 1
    },
    {
      "name": "test",
      "label": "Testing UDP Input",
      "udpPort": 8690,
      "sampleRate": 8000,
      "channels": 1
    }
  ]
}
```

Important fields:

- `name`: URL-safe stream id. A stream named `tower` is available at `/tower`. The name `multi` is reserved.
- `label`: display name shown in the UI.
- `udpPort`: UDP port where this server listens for RTLSDR-Airband audio.
- `sampleRate`: input rate from 1000 to 96000 Hz. Low Data supports 8000 and 16000 Hz.
- `channels`: `1` for mono or `2` for stereo/interleaved input.
- `udpHost`: optional per-stream UDP bind address. When omitted, `[udp].host` is used.

Use `localhost` on the server. For other devices use HTTPS through a reverse proxy or Go TLS so AudioWorklet can start.

```text
http://localhost:8585/
http://localhost:8585/tower
http://localhost:8585/test
```

## RTLSDR-Airband Configuration

In RTLSDR-Airband, each channel that should appear in the web player must have an `udp_stream` output pointing to this server.

If RTLSDR-Airband and UDP Airband Server run on the same host:

```conf
outputs: (
  {
    type = "udp_stream";
    dest_address = "127.0.0.1";
    dest_port = 8686;
    continuous = false;
  }
);
```

If RTLSDR-Airband runs on a different machine, use the IP address of the machine running UDP Airband Server:

```conf
outputs: (
  {
    type = "udp_stream";
    dest_address = "192.0.2.25";
    dest_port = 8686;
    continuous = false;
  }
);
```

For the example `test` stream:

```conf
outputs: (
  {
    type = "udp_stream";
    dest_address = "127.0.0.1";
    dest_port = 8690;
    continuous = false;
  }
);
```

The `dest_port` value in RTLSDR-Airband must match `udpPort` in `streams.json`. The sample rate and channel count in `streams.json` must also match the audio produced by RTLSDR-Airband.

With `continuous = false`, the receiver can stop sending UDP during silence. With `true`, it streams continuously and Last Heard reflects UDP activity, including silence.

## Starting The Server

Start with the default local config files:

```bash
./bin/udp-airband-server
```

Or pass explicit config paths:

```bash
./bin/udp-airband-server \
  --server-config /etc/udp-airband-server/server.conf \
  --config /etc/udp-airband-server/streams.json
```

For manual troubleshooting, start with `-D` to enable full debug output from the server and native Opus encoders:

```bash
./bin/udp-airband-server -D \
  --server-config /etc/udp-airband-server/server.conf \
  --config /etc/udp-airband-server/streams.json
```

Use `-D` only when running the server directly in a terminal. It forces debug logging, enables timestamps for terminal output, and can produce many audio diagnostics. It is not recommended for the normal `systemd` service command.

## Logging

The server logs to stdout/stderr, so `systemd` automatically stores the output in `journalctl`.

The default `info` level is intentionally soft enough for service use. It shows startup lines, stream binds, player URLs, connection/disconnection events, warnings, and errors. It does not print all audio diagnostics.

`server.conf` is local and ignored by Git, so production edits are not overwritten by `git pull`. If the file is missing, startup writes a new `server.conf` from the built-in default template and prints a visible warning block. When an upgrade adds settings, the server merges only the missing keys and atomically replaces the configuration file. Existing local values are preserved. If `streams.json` is missing, the server logs a warning and starts a built-in `test` stream on UDP port `8690`, mono, `8000 Hz`.

Configure the normal service log level in `server.conf`:

```conf
[logging]
level = info
timestamps = false
colors = false
```

Use `warn` or `error` for quieter service logs:

```conf
[logging]
level = warn
```

Use `debug` in the config only if you really want persistent debug logs in `journalctl`. For temporary troubleshooting, prefer running manually with `-D`:

```bash
./bin/udp-airband-server -D --server-config server.conf --config streams.json
```

`-D` logs WebSocket connections and closures by profile, saturated queues and Opus encoder lifecycle events. It also enables timestamps and colors.

## Web Admin

The administration page runs on a separate loopback-only port by default and is not served from the public player port. It can be configured in `server.conf`. For private IP access such as ZeroTier, generate a self-signed certificate so browsers treat the page as a secure context:

```bash
./bin/udp-airband-server --generate-cert
```

Then start the server and open Web Admin with `https://HOST:8584/`. The generator creates `certs/admin.key` and `certs/admin.crt`, updates `[admin]`, and asks whether the public stream server should use the same certificate too. Enabling SSL for the public player is optional and usually unnecessary behind a reverse proxy.

```conf
[admin]
enabled = true
host = 127.0.0.1
port = 8584
secure = true
key = certs/admin.key
cert = certs/admin.crt
```

Web Admin requires at least one enabled administrator stored in the same SQLite runtime database. Authentication supports multiple administrator accounts with scrypt password hashing, server-side SQLite sessions, CSRF protection, account/IP rate limits, and self-hosted ALTCHA Proof-of-Work v2 after three failed logins. Session tokens and ALTCHA secrets are never stored in browser storage.

If `ADMIN_AUTH_SECRET` and `ADMIN_ALTCHA_SECRET` are not provided, the first Web Admin startup creates `data/admin-secrets.env` with private random values and reuses that file on later starts. Keep this file private and include it in backups.

For managed production deployments, you may provide the secrets yourself in a root-owned environment file:

```bash
sudo install -m 600 -o airband -g airband /dev/null /etc/udp-airband-admin.env
printf 'ADMIN_AUTH_SECRET=%s\n' "$(openssl rand -base64 48)" | sudo tee -a /etc/udp-airband-admin.env >/dev/null
printf 'ADMIN_ALTCHA_SECRET=%s\n' "$(openssl rand -base64 48)" | sudo tee -a /etc/udp-airband-admin.env >/dev/null
printf 'ADMIN_TRUSTED_PROXIES=127.0.0.1,::1\n' | sudo tee -a /etc/udp-airband-admin.env >/dev/null
```

Use `./bin/udp-airband-server --help` to print the complete command reference, including Web Admin, TLS, migration, logging, and administrator account flags. Basic administrator account management is handled from the server CLI:

```bash
./bin/udp-airband-server --createuser USER
./bin/udp-airband-server --createuser USER --password 'PASSWORD'
./bin/udp-airband-server --modifyuser USER --password
./bin/udp-airband-server --modifyuser USER --password 'NEW_PASSWORD'
./bin/udp-airband-server --modifyuser USER disable
./bin/udp-airband-server --modifyuser USER enable
./bin/udp-airband-server --deleteuser USER
./bin/udp-airband-server --listusers
```

Changing a password, disabling, or deleting an account immediately closes that account's active sessions. Deletion requires terminal confirmation and is retained as an auditable soft deletion. Creation, modification, and deletion timestamps are stored in SQLite. A deleted username can later be recreated with `--createuser`.

If `--password` is omitted or passed without a value, the command prompts for the password without echo, similar to Linux account tools. Passwords supplied directly with `--password VALUE` may be retained in shell history or briefly visible in the process list. Administrator passwords require at least 5 characters; weak-looking passwords are accepted with a warning so private lab installs are not blocked. For the first or primary administrator, the compatibility command `./bin/udp-airband-server --admin-setup` also prompts interactively without echo. Custom paths can be passed with `--server-config`, `--data-dir`, and `--sqlite-file`.

If you use the protected environment file, add it to the `systemd` service:

```ini
[Service]
EnvironmentFile=-/etc/udp-airband-admin.env
```

The complete list of supported authentication settings and safe defaults is in [`.env.example`](.env.example). Both secrets must contain at least 32 bytes and must be different. Startup fails while Web Admin is enabled if secrets, rate limits, ALTCHA parameters, or trusted-proxy ranges are unsafe. The default session lasts 8 hours with a 30-minute inactivity timeout. These limits can be set with `session_ttl_seconds` and `session_idle_seconds` under `[admin]` in `server.conf`; the matching environment variables override the file when present. Login limits are 20 attempts per IP and 15 per account in 15 minutes. Challenge generation is limited to 10 per IP and 10 per account per minute. Responses over those limits use HTTP `429` and `Retry-After`.

### Reverse proxy and Cloudflare

Keep Go bound to `127.0.0.1:8584`; do not expose that port in the firewall. Cloudflare should use **Full (strict)** to a valid certificate on Apache. Apache may proxy HTTPS publicly to Go over loopback HTTP. Enable `proxy`, `proxy_http`, `headers`, and `remoteip`, then configure the virtual host along these lines:

```apache
RemoteIPHeader CF-Connecting-IP
# Add every current Cloudflare IPv4 and IPv6 range as RemoteIPTrustedProxy.
RemoteIPTrustedProxy 173.245.48.0/20
# ...remaining current Cloudflare ranges...

ProxyPreserveHost On
ProxyPass        / http://127.0.0.1:8584/
ProxyPassReverse / http://127.0.0.1:8584/

# Overwrite, never append, the values passed to Go.
RequestHeader set X-Forwarded-For "expr=%{REMOTE_ADDR}"
RequestHeader set X-Forwarded-Host "expr=%{HTTP_HOST}"
RequestHeader set X-Forwarded-Proto "https"
```

Download the complete, current Cloudflare ranges from `https://www.cloudflare.com/ips/`; the single range above is only a syntax example. Run `apache2ctl configtest` before reloading Apache. `ADMIN_TRUSTED_PROXIES` must contain only the address or CIDR of the proxy that connects directly to Go. With Apache on the same host, keep `127.0.0.1,::1`. Do not put Cloudflare ranges there unless Cloudflare connects directly to Go.

Go ignores `CF-Connecting-IP`, `X-Forwarded-For`, `X-Forwarded-Host`, and `X-Forwarded-Proto` when the immediate peer is not trusted. The proxy must overwrite forwarded headers so a browser cannot choose its own rate-limit IP. A trusted `X-Forwarded-Proto: https` marks the session cookie `Secure` while preserving HTTP on the internal Apache-to-Go hop; Go does not redirect that internal request.

The failed-login flow is persistent: attempts 1-3 check the password without ALTCHA; the third failure enables the challenge requirement; attempt 4 and every later attempt must consume a fresh, short-lived challenge before password hashing. Waiting or changing IP does not clear it. Only a successful login resets the account counter. A successful login invalidates previous sessions for that same administrator account, without affecting other administrators. Each login is retained in the local SQLite audit history with its administrator username, untruncated client IP, start/end timestamps, close reason, and successful stream-change count. The first change stores one pre-change stream snapshot for future session-level rollback; later changes do not replace that baseline.

It can also be moved to another port for one run:

```bash
./bin/udp-airband-server --webserver 8584
```

`--webserver PORT` takes priority over `[admin].enabled` and `[admin].port`. The startup log reports `webadmin_config_override` so it is clear that command-line values replaced the configuration file. The older `--webadmin PORT` spelling remains available as a compatible alias.

The admin server uses `[admin].host`, which defaults to `127.0.0.1`. Open it securely from another computer with an SSH tunnel:

```bash
ssh -L 8584:127.0.0.1:8584 user@SERVER_IP
```

Then open `http://127.0.0.1:8584/` in the local browser. Do not expose this port directly to the internet: the page can add, edit, and remove feeds, change UDP hosts, ports, sample rates, and channel counts, and request a server restart.

The stream editor lets you drag streams to reorder them, assign them to named receiver sections, and change the section order. The `sections` array defines section order, and the `streams` array defines stream order; optional `sectionId` assigns each stream to a section. Web Admin saves the same `streams.json` file that you can edit manually. Layout-only changes preserve listeners. Applying feed changes validates the complete configuration and updates `streams.json` without restarting Go. The yellow **Reload streams** button rereads direct edits to `streams.json` through the same validation and rollback path. Display-name-only changes preserve current listeners. Adding or removing a stream preserves unrelated audio sessions and encoders. Changing a route or its transport notifies affected players. A failed bind triggers rollback of the runtime inputs. Check manual edits on disk before restarting.

When upgrading from a release that stored layout in SQLite, export it once before starting the new release: `./bin/udp-airband-server --export-stream-layout --config /path/streams.json --sqlite-file /path/localdb.sqlite`. The tool backs up the original file, preserves the existing order and assignments, and refuses to overwrite a file that already has `sections`. Old database layout rows are ignored by the server.

The connected-user chart uses the server's internal unique client counter instead of parsing logs. One-minute samples are retained for 12 hours in SQLite.

After a restart request, Web Admin checks the server automatically. It confirms the restart next to the button once a new process responds. If the server is still unreachable after 15 seconds, the panel shows a delay notice and keeps checking. You can leave the page open.

The restart button sends the process a graceful termination signal after confirmation. Web Admin detects `systemd` from its runtime environment and warns whether the service must be configured for automatic restart or the console process will need to be started manually. A `systemd` unit should include, for example:

```ini
[Service]
WorkingDirectory=/opt/udp-airband-server
ExecStart=/opt/udp-airband-server/bin/udp-airband-server --webserver 8584
EnvironmentFile=-/etc/udp-airband-admin.env
User=airband
Group=airband
Restart=always
RestartSec=5
```

Then open the home page:

```text
http://localhost:8585/
```

Open a stream page, then press `Start Audio`. Browsers require a user gesture before audio playback can begin.

## HTTPS / TLS

The server can serve HTTPS directly on the same host and port configured in `[web]`.

```conf
[web]
host = 0.0.0.0
port = 8585

[ssl]
enabled = true
key = /etc/letsencrypt/live/example.com/privkey.pem
cert = /etc/letsencrypt/live/example.com/fullchain.pem
```

For local testing, you can create a self-signed certificate:

```bash
openssl req -x509 -newkey rsa:2048 -nodes \
  -keyout selfsigned.key \
  -out selfsigned.crt \
  -days 365 \
  -subj "/CN=localhost"
```

Then point `server.conf` to those files:

```conf
[ssl]
enabled = true
key = /opt/udp-airband-server/selfsigned.key
cert = /opt/udp-airband-server/selfsigned.crt
```

Then open:

```text
https://SERVER_IP:8585/
```

When SSL is active, the player switches from HTTP to HTTPS on `[web].port`; it does not start a second HTTP listener. If `enabled = true` but `key` or `cert` is missing, unreadable, or points to a non-existing file, the server logs `ssl_fallback_http` and starts HTTP on the same port instead.

Browsers will warn about self-signed certificates because they are not trusted by default. This is acceptable for local testing, but a trusted certificate, such as Let's Encrypt, is recommended for public access.

## Audio Profiles

Single-stream and multistream players offer three permanent profiles:

| Profile | Format | Fixed parameters |
| --- | --- | --- |
| RAW | Original float32 PCM | UDP input sample rate and channel count |
| Normal (default) | IMA ADPCM | Frames up to 40 ms; audio sent only when UDP arrives |
| Low Data | Mono/stereo Opus encoded directly with libopus | 20 ms; 20 kb/s at 8 kHz and 32 kb/s at 16 kHz per channel |

All profiles require AudioWorklet and HTTPS or localhost. Low Data also requires compatible WebCodecs Opus decoding. Missing browser support is reported without automatically switching codecs. Volume and mute controls are local, with the same interface for every profile.

Audio requires no server.conf or command-line settings. Old [compressed] and [audio] sections are ignored; startup does not add or modify their parameters. AAC, HLS, Ogg, and their playback fallbacks have been removed. The server requires the native module and libopus to provide all three profiles.

After UDP stops, Low Data finishes the last partial frame and drains libopus delay once. No ongoing silence packets are sent. Status and heartbeat traffic continues. The AudioWorklet uses a local startup clock capped at 100 ms, so even a shorter isolated burst plays without another UDP packet.

Local RAW relays connected directly over loopback with `?internal=1` are excluded from global user counts, per-stream listener counts, and user history. Legacy local `opus-mirror-*` client IDs receive the same treatment. Public or reverse-proxied requests are always counted, even if they use those identifiers. Relays continue receiving the original audio.

One Opus encoder is shared by all listeners of a frequency and remains alive for 10 seconds after the last listener leaves. Complete 20 ms frames are encoded and sent immediately on UDP arrival; the AudioWorklet controls playback timing. A full 100 ms batch leaves at most 30 ms of startup delay. Brief stalls under 200 ms resume immediately. These limits concern the playback queue only.

Normal broadcasts identical ADPCM frames to its listeners and sends no audio during UDP gaps. Each frame includes decoder state so playback can resume after silence.

For diagnostics, run ./bin/udp-airband-server -D and inspect opus_audio_diagnostics. In the browser, getAudioDiagnostics() reports decoder and AudioWorklet diagnostics. Background playback should be checked on the target device.

## Player Controls

The stream page shows listener count, UDP/stream state, buffering, bandwidth, last transmission time, mode, gain, waveform, and audio level.

The player shows `Waiting for UDP` after three seconds without input. Its WebSocket can still be connected. Press the status control to pause or resume audio. Public counts use unique browser IDs with open audio, including during squelch. The player counts its own frequency, the home and multistream pages show the server total. Admin also counts connected player pages before audio starts. Geo Live uses connected clients while the historical map groups cached anonymized networks.

Last transmission time is tracked by the server and persisted in SQLite, so the home page and new listeners can still see the latest known activity after a server restart.

The home page lists all configured feeds under `Real-time Airband audio streams`, shows the listener count, language selector, route, channel/sample-rate information, and the server-side last transmission time for each feed.

## Test Tools

The `tools/` directory contains helper scripts for sending synthetic or file-based audio to the example `test` UDP stream on port `8690`.

See [`tools/README.md`](tools/README.md) for usage details.
