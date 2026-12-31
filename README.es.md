# UDP Airband Server v3.1
[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/OA6DXV/udp-airband-server)

[English document here](README.md)

UDP Airband Server es un servidor web en Go para escuchar desde el navegador una o mas salidas UDP de [RTLSDR-Airband](https://github.com/rtl-airband/RTLSDR-Airband).

RTLSDR-Airband es un receptor y daemon de streaming airband de codigo abierto. Usa receptores SDR para demodular canales de voz analogicos AM/NFM, comunmente frecuencias aeronauticas, y puede enviar cada canal recibido a varias salidas como Icecast, PulseAudio, archivos o audio UDP crudo. Revisa el [proyecto RTLSDR-Airband](https://github.com/rtl-airband/RTLSDR-Airband) y su [documentacion de salida UDP](https://github.com/rtl-airband/RTLSDR-Airband/wiki/Configuring-UDP-outputs) para la parte del receptor.

Este proyecto va despues de RTLSDR-Airband. RTLSDR-Airband recibe y demodula la senal de radio, luego envia muestras de audio crudas por UDP. UDP Airband Server recibe esos paquetes UDP, mantiene el estado del stream y expone un reproductor web con contador de usuarios, ultima transmision, grafica de onda, medidor de nivel, reproduccion sin compresion y modo comprimido de menor ancho de banda.

El objetivo es tener un listener web privado y simple para feeds airband locales o remotos: ejecutas RTLSDR-Airband cerca de la antena, envias cada canal como audio UDP a este servidor y abres la pagina desde un telefono, tablet o navegador de escritorio.

## Que Es El Audio UDP?

La salida `udp_stream` de RTLSDR-Airband envia muestras de audio directamente sobre UDP/IP. No hay playlist, contenedor multimedia, protocolo de metadata ni negociacion de reconexion dentro del stream UDP. Es simplemente data PCM cruda enviada a una direccion IP y puerto.

Para este servidor, cada stream UDP debe ser PCM float de 32 bits little-endian:

- Mono: `L L L ...`
- Stereo: interleaved `L R L R ...`
- Sample rate: normalmente `8000 Hz`, o `16000 Hz` cuando RTLSDR-Airband fue compilado con soporte NFM

La utilidad de este enfoque es la baja latencia y la simplicidad. RTLSDR-Airband puede seguir usando su salida UDP nativa, mientras este servidor se encarga del trabajo especifico del navegador: WebSockets, audio comprimido, estado visual, selector de idioma, usuarios activos e interfaz web.

## Instalacion

### Binarios de Linux

Elige el paquete según la arquitectura del sistema operativo. En Debian y Raspberry Pi OS puedes consultarla con `dpkg --print-architecture`, incluso si el kernel es de 64 bits.

| Sistema | Paquete |
|---|---|
| PC o VPS de 64 bits | `amd64` |
| ARM de 64 bits | `arm64` |
| ARM de 32 bits con punto flotante por hardware, ARMv7 o superior | `armhf` |

Los paquetes se compilan con Debian 12 y requieren glibc y `libopus0` de la misma arquitectura. ARMv6 queda fuera del objetivo ARMHF. Descarga el archivo correspondiente y `SHA256SUMS` de los artefactos de la compilación. En una carpeta nueva ejecuta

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

Antes de actualizar desde v2.0, respalda `server.conf`, `streams.json` y el directorio `data/` con el servicio detenido. Conserva sus rutas, el usuario y los permisos. Sustituye el comando de Node.js en el servicio por la ruta al binario. Ejecuta una sola instancia por base de datos y conjunto de puertos.

### Compilar desde el código fuente

Usa Go 1.25 o superior, CGO y un compilador de C. Desde la raíz del proyecto ejecuta

```bash
sudo apt install build-essential libopus0
make build
cp -n streams.example.json streams.json
./bin/udp-airband-server
```

En el primer arranque, revisa `server.conf` y `streams.json`. El proceso sale después de crear o completar la configuración. Para una prueba local, usa `127.0.0.1` en los hosts de UDP, web y admin, incluidas las entradas explícitas en cada stream. Vuelve a iniciar el ejecutable.

El binario incluye SQLite, el reproductor, los AudioWorklets, el panel y ALTCHA. En otro equipo Linux compatible, instala `libopus0` y copia el binario. Usa el mismo directorio de trabajo o indica explícitamente `--server-config`, `--config` y `--data-dir`. Por defecto, las rutas relativas parten del directorio de trabajo y la base SQLite se resuelve dentro de `data/`. Apaga el servidor anterior antes de reutilizar sus archivos o puertos.

`make test` ejecuta las pruebas de Go. `make verify` añade la detección de carreras y las pruebas de interfaz e integración en Node.js 22.13 o superior. El servidor funciona sin Node.js ni npm. Para compilar los tres paquetes desde Debian 12 AMD64, instala las dependencias de la tarea `linux` de [.github/workflows/test.yml](.github/workflows/test.yml) y ejecuta `make release`. Los paquetes y las sumas SHA-256 quedan en `dist/`.

## Configuracion Del Servidor

`server.conf` controla como escucha este servidor web y desde donde carga la lista de streams. Si el archivo no existe, el servidor lo genera al iniciar desde una plantilla predeterminada interna:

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

Campos importantes:

- `[udp].host`: direccion UDP predeterminada para streams que no definan su propio `udpHost`.
- `[web].host` y `[web].port`: direccion y puerto para la interfaz web. El mismo puerto se usa para HTTP o HTTPS segun `[ssl]`.
- `[admin].enabled`: activa el servidor Web Admin separado. Esta en `true` por defecto y queda enlazado a loopback salvo que cambies `[admin].host`.
- `[admin].secure`: cuando esta en `true`, Web Admin corre sobre HTTPS usando `[admin].key` y `[admin].cert`, y los desafios ALTCHA permanecen activos. Cuando esta en `false`, Web Admin corre por HTTP y ALTCHA se desactiva porque los navegadores requieren HTTPS o localhost para ese desafio. Los rate limits siguen activos, pero la proteccion contra fuerza bruta se reduce.
- `[admin].host` y `[admin].port`: direccion y puerto de Web Admin. Conserva el host loopback predeterminado salvo que el acceso este protegido por un tunel SSH o reverse proxy autenticado.
- `[streams].file`: archivo JSON que define los feeds.
- `[storage].sqlite_file`: ruta de la base SQLite. Las rutas relativas se resuelven dentro del directorio de datos de ejecucion (`data/` de forma predeterminada).
- `[geo].enabled`: activa la geolocalizacion server-side mediante ipwhois. Esta activada por defecto y mantiene las IP publicas anonimizadas antes de guardarlas.
- `[geo].key`: reservado para futuros proveedores de geolocalizacion que requieran API key. ipwhois no requiere una, asi que puede quedar vacio.
- `[geo].cache_ttl_days`: vuelve a consultar la ubicacion de redes publicas despues de 30 dias de forma predeterminada.
- `[geo].timeout_ms`: tiempo maximo permitido para una consulta. La consulta nunca bloquea la conexion de un listener.
- `[geo].ipv4_anonymize` y `[geo].ipv6_anonymize`: documentan las politicas obligatorias de anonimizacion `/24` y `/48`.
- `[logging].level`: nivel de logging amigable para servicio. Valores soportados: `off`, `error`, `warn`, `info` y `debug`. El valor predeterminado es `info`.
- `[logging].timestamps`: usa `true` para anteponer timestamps ISO. Con `systemd`, normalmente puede quedar en `false` porque `journalctl` ya agrega timestamps.
- `[logging].colors`: usa `true` para colorear logs en terminal. Mantenlo en `false` para logs normales de servicio con `systemd`.
- `[ssl]`: modo HTTPS opcional para el mismo host y puerto de `[web]`. Activalo y define rutas validas `key` y `cert` cuando quieras que el servidor Go sirva TLS directamente. Si SSL esta activado pero faltan las rutas del certificado o son invalidas, el servidor muestra un warning y cae a HTTP en el mismo puerto.

Las métricas, Last Heard, la geolocalización y la autenticación de Web Admin usan SQLite en `data/localdb.sqlite` por defecto. La definición, el orden y las secciones de los streams se guardan en `streams.json`. SQLite y libopus son necesarios incluso con `[admin].enabled = false`.

Si una actualizacion detecta los archivos heredados `data/user-history.json`, `data/last-heard.json` o `data/geo-cache.json`, el inicio muestra una advertencia de migracion. Detiene el servidor y ejecuta:

```bash
./bin/udp-airband-server --migrate
```

La migracion es unidireccional de JSON a SQLite. Pide confirmacion `Y/N`, combina los registros heredados con la base SQLite y mueve los JSON originales a una carpeta con fecha dentro de `data/legacy-json-backups/`. Ya no se admite migrar de SQLite a JSON.

### Geolocalizacion Opcional Y Privacidad

Cuando `[geo].enabled = true`, el servidor puede usar [ipwhois](https://ipwhois.io/) para guardar en cache unicamente el pais y la ciudad devueltos para la red de un listener. El pais y la ciudad se almacenan exactamente como los entrega el proveedor y no se traducen.

La IP publica completa solo se usa temporalmente en memoria para realizar la consulta y nunca se escribe en JSON, SQLite ni en los logs de la aplicacion. Antes de persistirla, una IPv4 se reduce a su red `/24` (`8.8.8.45` pasa a `8.8.8.0`) y una IPv6 a `/48`. El cache evita consultas repetidas y se renueva despues de 30 dias. Si una renovacion falla, se conserva la ubicacion anterior.

Las direcciones privadas, loopback, link-local y otras direcciones no publicas nunca se envian a ipwhois. Se almacenan sin truncar con `Local IP` como pais y ciudad. La geolocalizacion es best-effort: un timeout, error del proveedor o limite de consultas nunca retrasa ni rechaza una conexion de audio.

`streams.json` define los feeds:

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

Campos importantes:

- `name`: id seguro para URL. Un stream llamado `tower` queda disponible en `/tower`. El nombre `multi` está reservado.
- `label`: nombre visible en la UI.
- `udpPort`: puerto UDP donde este servidor escucha el audio de RTLSDR-Airband.
- `sampleRate`: frecuencia de entrada entre 1000 y 96000 Hz. Internet lento admite 8000 y 16000 Hz.
- `channels`: `1` para mono o `2` para stereo/interleaved.
- `udpHost`: direccion UDP opcional por stream. Si se omite, se usa `[udp].host`.

Usa `localhost` en el servidor. Para otros dispositivos, configura HTTPS mediante proxy inverso o TLS en Go para que funcione AudioWorklet.

```text
http://localhost:8585/
http://localhost:8585/tower
http://localhost:8585/test
```

## Configuracion De RTLSDR-Airband

En RTLSDR-Airband, cada canal que quieras mostrar en el reproductor web debe tener una salida `udp_stream` apuntando a este servidor.

Si RTLSDR-Airband y UDP Airband Server corren en el mismo host:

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

Si RTLSDR-Airband corre en otra maquina, usa la IP de la maquina donde corre UDP Airband Server:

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

Para el stream de ejemplo `test`:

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

El valor `dest_port` en RTLSDR-Airband debe coincidir con `udpPort` en `streams.json`. El sample rate y la cantidad de canales en `streams.json` tambien deben coincidir con el audio producido por RTLSDR-Airband.

Con `continuous = false` el receptor puede dejar de enviar UDP durante los silencios. Con `true` el envío es continuo y Last Heard registra actividad UDP incluso durante los silencios.

## Iniciar El Servidor

Inicia usando los archivos locales predeterminados:

```bash
./bin/udp-airband-server
```

O pasa rutas explicitas:

```bash
./bin/udp-airband-server \
  --server-config /etc/udp-airband-server/server.conf \
  --config /etc/udp-airband-server/streams.json
```

Para diagnostico manual, inicia con `-D` para activar salida debug completa del servidor y de los encoders Opus nativos:

```bash
./bin/udp-airband-server -D \
  --server-config /etc/udp-airband-server/server.conf \
  --config /etc/udp-airband-server/streams.json
```

Usa `-D` solo cuando ejecutes el servidor directamente en una terminal. Fuerza logging debug, activa timestamps para la salida de terminal y puede generar muchos diagnosticos de audio. No se recomienda para el comando normal del servicio `systemd`.

## Logging

El servidor escribe logs en stdout/stderr, asi que `systemd` guarda automaticamente esa salida en `journalctl`.

El nivel predeterminado `info` es intencionalmente suave para uso como servicio. Muestra lineas de arranque, streams cargados, URLs del player, conexiones/desconexiones, warnings y errores. No imprime todos los diagnosticos de audio.

`server.conf` es local y queda ignorado por Git, por lo que los cambios de produccion no se sobrescriben con `git pull`. Si el archivo no existe, el arranque escribe un nuevo `server.conf` desde la plantilla predeterminada interna y muestra un bloque de warning visible. Cuando una actualización añade opciones, el servidor incorpora las claves que faltan y reemplaza el archivo de forma atómica. Los valores locales existentes se conservan. Si falta `streams.json`, el servidor muestra un warning e inicia un stream interno `test` en el puerto UDP `8690`, mono, `8000 Hz`.

Configura el nivel normal del servicio en `server.conf`:

```conf
[logging]
level = info
timestamps = false
colors = false
```

Usa `warn` o `error` para logs mas silenciosos en servicio:

```conf
[logging]
level = warn
```

Usa `debug` en la configuracion solo si realmente quieres logs debug persistentes en `journalctl`. Para diagnostico temporal, es mejor correr manualmente con `-D`:

```bash
./bin/udp-airband-server -D --server-config server.conf --config streams.json
```

`-D` muestra la apertura y cierre de conexiones WebSocket por perfil, las colas saturadas y el ciclo de vida de los codificadores Opus. Activa también marcas de tiempo y colores.

## Administracion Web

La pagina de administracion corre por defecto en un puerto separado solo en loopback y no se publica desde el puerto del reproductor. Puede configurarse en `server.conf`. Para acceso por IP privada como ZeroTier, genera un certificado self-signed para que el navegador trate la pagina como contexto seguro:

```bash
./bin/udp-airband-server --generate-cert
```

Luego inicia el servidor y abre Web Admin con `https://HOST:8584/`. El generador crea `certs/admin.key` y `certs/admin.crt`, actualiza `[admin]` y pregunta si tambien quieres usar el mismo certificado en el servidor publico de streams. Activar SSL para el reproductor publico es opcional y normalmente innecesario detras de un reverse proxy.

```conf
[admin]
enabled = true
host = 127.0.0.1
port = 8584
secure = true
key = certs/admin.key
cert = certs/admin.crt
```

Web Admin requiere al menos un administrador habilitado guardado en la misma base SQLite de ejecucion. La autenticacion permite multiples cuentas de administrador con contrasenas scrypt, sesiones SQLite del lado del servidor, proteccion CSRF, limites por cuenta/IP y ALTCHA Proof-of-Work v2 autohospedado despues de tres logins fallidos. Los tokens de sesion y secretos ALTCHA nunca se guardan en el almacenamiento del navegador.

Si `ADMIN_AUTH_SECRET` y `ADMIN_ALTCHA_SECRET` no existen, el primer arranque de Web Admin crea `data/admin-secrets.env` con valores privados aleatorios y reutiliza ese archivo en los siguientes inicios. Manten este archivo privado e incluyelo en tus respaldos.

Para despliegues de produccion administrados, tambien puedes proporcionar los secretos manualmente en un archivo de entorno protegido:

```bash
sudo install -m 600 -o airband -g airband /dev/null /etc/udp-airband-admin.env
printf 'ADMIN_AUTH_SECRET=%s\n' "$(openssl rand -base64 48)" | sudo tee -a /etc/udp-airband-admin.env >/dev/null
printf 'ADMIN_ALTCHA_SECRET=%s\n' "$(openssl rand -base64 48)" | sudo tee -a /etc/udp-airband-admin.env >/dev/null
printf 'ADMIN_TRUSTED_PROXIES=127.0.0.1,::1\n' | sudo tee -a /etc/udp-airband-admin.env >/dev/null
```

Usa `./bin/udp-airband-server --help` para mostrar la referencia completa de comandos, incluyendo Web Admin, TLS, migracion, logging y flags de cuentas administradoras. La gestion basica de administradores se hace desde la linea de comandos del servidor:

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

Cambiar la contrasena, deshabilitar o eliminar una cuenta cierra inmediatamente sus sesiones activas. La eliminacion pide confirmacion en la terminal y se conserva como baja logica auditable. SQLite almacena las fechas de creacion, modificacion y eliminacion. Un username eliminado puede recrearse despues con `--createuser`.

Si se omite `--password` o se pasa sin valor, el comando solicita la contrasena sin mostrarla, parecido a las herramientas de cuentas de Linux. Las contrasenas proporcionadas directamente con `--password VALUE` pueden quedar en el historial del shell o aparecer brevemente en la lista de procesos. Las contrasenas de administrador requieren al menos 5 caracteres; las que parezcan debiles se aceptan con una advertencia para no bloquear instalaciones privadas de laboratorio. Para el primer administrador o cuenta principal, el comando compatible `./bin/udp-airband-server --admin-setup` tambien solicita la contrasena interactivamente sin mostrarla. Las rutas personalizadas pueden indicarse con `--server-config`, `--data-dir` y `--sqlite-file`.

Si usas el archivo de entorno protegido, agregalo al servicio `systemd`:

```ini
[Service]
EnvironmentFile=-/etc/udp-airband-admin.env
```

La lista completa de variables y valores seguros esta en [`.env.example`](.env.example). Ambos secretos deben contener al menos 32 bytes y ser diferentes. Si Web Admin esta activo, el inicio falla cuando los secretos, limites, parametros ALTCHA o proxies confiables son inseguros. La sesion predeterminada dura 8 horas y vence tras 30 minutos de inactividad. Estos limites se configuran con `session_ttl_seconds` y `session_idle_seconds` dentro de `[admin]` en `server.conf`; las variables de entorno equivalentes tienen prioridad cuando existen. Los limites de login son 20 intentos por IP y 15 por cuenta cada 15 minutos. La generacion de desafios permite 10 por IP y 10 por cuenta cada minuto. Al excederlos se responde HTTP `429` con `Retry-After`.

### Reverse proxy y Cloudflare

Manten Go enlazado a `127.0.0.1:8584`; no publiques ese puerto en el firewall. Cloudflare debe usar **Full (strict)** hacia un certificado valido en Apache. Apache puede recibir HTTPS publico y comunicarse con Go por HTTP sobre loopback. Activa `proxy`, `proxy_http`, `headers` y `remoteip`, y configura el virtual host de esta forma:

```apache
RemoteIPHeader CF-Connecting-IP
# Agrega cada rango IPv4 e IPv6 actual de Cloudflare como RemoteIPTrustedProxy.
RemoteIPTrustedProxy 173.245.48.0/20
# ...los demas rangos actuales de Cloudflare...

ProxyPreserveHost On
ProxyPass        / http://127.0.0.1:8584/
ProxyPassReverse / http://127.0.0.1:8584/

# Sobrescribe; nunca agregues valores enviados por el cliente.
RequestHeader set X-Forwarded-For "expr=%{REMOTE_ADDR}"
RequestHeader set X-Forwarded-Host "expr=%{HTTP_HOST}"
RequestHeader set X-Forwarded-Proto "https"
```

Descarga todos los rangos actuales desde `https://www.cloudflare.com/ips/`; el unico rango mostrado arriba es solo un ejemplo de sintaxis. Ejecuta `apache2ctl configtest` antes de recargar Apache. `ADMIN_TRUSTED_PROXIES` debe contener unicamente la direccion o CIDR del proxy que se conecta directamente a Go. Si Apache esta en el mismo servidor, conserva `127.0.0.1,::1`. No pongas los rangos de Cloudflare ahi salvo que Cloudflare se conecte directamente a Go.

Go ignora `CF-Connecting-IP`, `X-Forwarded-For`, `X-Forwarded-Host` y `X-Forwarded-Proto` cuando el peer inmediato no es confiable. El proxy debe sobrescribir los encabezados reenviados para que un navegador no pueda elegir su IP de rate limit. Un `X-Forwarded-Proto: https` confiable marca la cookie como `Secure`, pero mantiene HTTP en el tramo interno Apache-Go; Go no redirige esa solicitud interna.

El flujo persistente es: los intentos 1-3 comprueban la contrasena sin ALTCHA; el tercer fallo activa el desafio; el intento 4 y todos los posteriores deben consumir un desafio nuevo y de vida corta antes de calcular la contrasena. Esperar o cambiar de IP no desactiva el requisito. Solo un login correcto reinicia el contador. Un login correcto invalida las sesiones anteriores de esa misma cuenta, sin afectar a los demas administradores. Cada login queda en el historial local SQLite con username, IP del cliente sin truncar, timestamps de inicio/fin, motivo de cierre y total de cambios exitosos en streams. El primer cambio guarda un unico snapshot previo para un futuro rollback por sesion; los cambios posteriores no reemplazan esa base.

Tambien puede moverse a otro puerto para una ejecucion:

```bash
./bin/udp-airband-server --webserver 8584
```

`--webserver PUERTO` tiene prioridad sobre `[admin].enabled` y `[admin].port`. El log de inicio muestra `webadmin_config_override` para dejar claro que los valores de la linea de comandos reemplazaron al archivo de configuracion. La forma anterior `--webadmin PUERTO` se conserva como alias compatible.

El servidor admin usa `[admin].host`, cuyo valor predeterminado es `127.0.0.1`. Para abrirlo de forma segura desde otra computadora, crea un tunel SSH:

```bash
ssh -L 8584:127.0.0.1:8584 usuario@IP_DEL_SERVIDOR
```

Luego abre `http://127.0.0.1:8584/` en el navegador local. No expongas este puerto directamente a internet: la pagina puede agregar, editar y eliminar feeds, cambiar hosts y puertos UDP, sample rates, canales y solicitar el reinicio del servidor.

Las secciones, asignaciones y orden se guardan en `streams.json`, no en SQLite. El orden de `sections` determina el orden de las secciones; el orden de `streams` determina el orden de los streams, y `sectionId` asigna cada stream a una seccion. Sin `sectionId`, queda sin agrupar. Web Admin edita el mismo archivo que puedes modificar manualmente. Los archivos sin `sections` siguen funcionando como listas sin agrupacion.

Para actualizar desde una version que guardaba la organizacion en SQLite, exportala una sola vez antes de iniciar la nueva version: `./bin/udp-airband-server --export-stream-layout --config /ruta/streams.json --sqlite-file /ruta/localdb.sqlite`. La herramienta crea un respaldo, conserva el orden y las asignaciones actuales y rechaza archivos que ya tienen `sections`. El servidor ignora la organizacion antigua de la DB.

Al aplicar cambios se valida la configuracion completa y se actualiza `streams.json` de forma atomica. El boton amarillo **Reload streams** vuelve a leer los cambios hechos directamente en el archivo y los aplica con la misma validacion y restauracion ante errores. Los cambios de orden, secciones o nombres visibles conservan los listeners y encoders actuales. Agregar o eliminar un stream conserva las sesiones y los codificadores de las demás frecuencias. Los cambios de ruta o de entrada notifican a los oyentes afectados. Comprueba las ediciones manuales del archivo antes de reiniciar si falla una recarga. Si no se puede abrir un puerto UDP nuevo, se restaura la configuracion anterior en ejecucion sin reemplazar el archivo con la propuesta fallida.

La grafica de usuarios conectados utiliza el contador interno de clientes unicos del servidor en lugar de analizar logs. Las muestras de un minuto se conservan durante 12 horas en SQLite.

Después de solicitar un reinicio, Web Admin comprueba el estado del servidor automáticamente. Cuando responde un proceso nuevo, el panel confirma el reinicio junto al botón. Si el servidor sigue sin responder después de 15 segundos, el panel avisa de la demora y continúa comprobando el estado. Puedes dejar la página abierta.

El boton de reinicio envia una senal de cierre controlado despues de pedir confirmacion. Web Admin detecta `systemd` mediante el entorno de ejecucion y avisa si el servicio debe configurarse para reinicio automatico o si el proceso iniciado en consola tendra que arrancarse manualmente. Una unidad de `systemd` debe incluir, por ejemplo:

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

Luego abre la pagina principal:

```text
http://localhost:8585/
```

Abre una pagina de stream y presiona `Start Audio`. Los navegadores requieren una accion del usuario antes de permitir audio.

## HTTPS / TLS

El servidor puede servir HTTPS directamente en el mismo host y puerto configurado en `[web]`.

```conf
[web]
host = 0.0.0.0
port = 8585

[ssl]
enabled = true
key = /etc/letsencrypt/live/example.com/privkey.pem
cert = /etc/letsencrypt/live/example.com/fullchain.pem
```

Para pruebas locales, puedes crear un certificado autogenerado:

```bash
openssl req -x509 -newkey rsa:2048 -nodes \
  -keyout selfsigned.key \
  -out selfsigned.crt \
  -days 365 \
  -subj "/CN=localhost"
```

Luego apunta `server.conf` a esos archivos:

```conf
[ssl]
enabled = true
key = /opt/udp-airband-server/selfsigned.key
cert = /opt/udp-airband-server/selfsigned.crt
```

Luego abre:

```text
https://SERVER_IP:8585/
```

Cuando SSL esta activo, el player cambia de HTTP a HTTPS en `[web].port`; no inicia un segundo listener HTTP. Si `enabled = true` pero `key` o `cert` falta, no se puede leer o apunta a un archivo inexistente, el servidor muestra `ssl_fallback_http` e inicia HTTP en el mismo puerto.

Los navegadores mostraran una advertencia con certificados autogenerados porque no son confiables por defecto. Esto sirve para pruebas locales, pero para acceso publico se recomienda un certificado confiable, como Let's Encrypt.

## Perfiles De Audio

Los reproductores individual y multistream ofrecen tres perfiles permanentes:

| Perfil | Formato | Parametros fijos |
| --- | --- | --- |
| RAW | PCM float32 original | Sample rate y canales de la entrada UDP |
| Normal (predeterminado) | IMA ADPCM | Frames de hasta 40 ms; solo envia audio cuando llega UDP |
| Internet lento | Opus mono/estéreo con libopus directo | 20 ms; 20 kb/s a 8 kHz y 32 kb/s a 16 kHz por canal |

Los tres perfiles usan AudioWorklet y requieren HTTPS o localhost. Internet lento tambien requiere WebCodecs con decodificacion Opus compatible. Si falta soporte del navegador, el reproductor muestra el error sin cambiar automaticamente de codec. Los controles de volumen y silencio son locales y conservan la misma interfaz al cambiar de perfil.

No hay opciones de audio que configurar en server.conf ni en la linea de comandos. Las secciones antiguas [compressed] y [audio] se ignoran; el servidor no agrega ni modifica sus parametros. AAC, HLS, Ogg y sus fallbacks fueron retirados. El servidor requiere el modulo nativo y libopus para ofrecer los tres perfiles.

Cuando deja de llegar UDP, Internet lento completa la última trama y entrega las muestras pendientes de libopus una sola vez. Durante la pausa solo continúa el tráfico de control. El reloj local del AudioWorklet da un margen inicial máximo de 100 ms y permite reproducir incluso ráfagas más cortas sin esperar otro paquete.

Todos los oyentes de una frecuencia comparten un encoder Opus. Cuando se va el ultimo oyente, se conserva durante 10 segundos. Los frames completos se codifican y envian inmediatamente al llegar por UDP; el AudioWorklet controla el ritmo de reproduccion. Con 100 ms de audio acumulado, quedan como máximo 30 ms de espera inicial. Tras una interrupción inferior a 200 ms, la reproducción se reanuda de inmediato. Estos límites se refieren solo a la cola de reproducción.

Normal envia el mismo frame ADPCM a todos los oyentes y deja de consumir ancho de banda de audio si no llega UDP. Cada frame lleva su estado de decodificacion para reanudar tras un silencio.

Para diagnosticar, ejecuta ./bin/udp-airband-server -D y consulta opus_audio_diagnostics. En el navegador, getAudioDiagnostics() muestra diagnosticos del decoder y del AudioWorklet. La reproduccion en background debe comprobarse en el dispositivo objetivo.

## Controles Del Reproductor

La pagina del stream muestra contador de usuarios, estado UDP/stream, buffered, bandwidth, ultima transmision, modo, ganancia, grafica de onda y nivel de audio.

El reproductor indica `Esperando UDP` tras tres segundos sin entrada. El WebSocket puede seguir conectado. Pulsa el estado para pausar o reanudar el audio. Los contadores públicos muestran navegadores únicos con audio abierto, incluso durante silencios. La página individual cuenta su frecuencia y la portada y multistream muestran el total del servidor. El panel también muestra los usuarios conectados antes de iniciar el audio. Geo Live usa los clientes conectados y el mapa histórico agrupa redes anonimizadas en caché.

La ultima transmision es detectada por el servidor y se guarda en SQLite, asi la pagina principal y nuevos oyentes pueden ver la ultima actividad conocida incluso despues de reiniciar el servidor.

La pagina principal lista todos los feeds configurados bajo `Real-time Airband audio streams`, muestra oyentes, selector de idioma, ruta, informacion de canales/sample rate y la ultima transmision detectada por el servidor para cada feed.

## Herramientas De Prueba

La carpeta `tools/` contiene scripts auxiliares para enviar audio sintetico o basado en archivos al stream UDP de ejemplo `test` en el puerto `8690`.

Consulta [`tools/README.es.md`](tools/README.es.md) para detalles de uso en espanol, o [`tools/README.md`](tools/README.md) para la version en ingles.
