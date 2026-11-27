# echonet-lite-exporter

A simple, read-only Prometheus exporter for ECHONET Lite home air conditioners.

- **Single executable, zero external dependencies.** Uses only the Go standard
  library.
- **DHCP-friendly discovery.** Periodically rediscovers devices on the LAN.
  Stable device IDs keep measurement history together across IP changes.
- **Focused on monitoring.** Collects appliance state, temperatures, power, and
  energy without changing appliance settings.

History continuity requires a stable device identifier. Falling back to IP-based
identity creates new series when the address changes.

## Run

Build with Go 1.26 or later:

```sh
CGO_ENABLED=0 go build -o echonet-lite-exporter .
./echonet-lite-exporter
```

With no targets, discover air conditioners using the node instance list (EPC
`0xD6`) over IPv4 multicast. Use `--interface LAN_INTERFACE` (interface name or local IPv4 address) to select the local
LAN interface on a multi-interface host. UDP port 3610 must be available;
requests and responses must be able to reach the LAN. Each discovery pass sends
two queries to tolerate lost UDP responses. Discovery is repeated
every 300 seconds. Explicit targets disable discovery:

```sh
./echonet-lite-exporter --target 192.0.2.10 --target 192.0.2.11/013001
```

These documentation addresses are placeholders. `--target` takes IPv4 and an
optional home-air-conditioner EOJ (default `013001`). IPv6 and other appliance
classes are not currently supported.

## Property selection

`--detect=true` is the default. It reads the Get property map (`0x9F`) and
selects all advertised EPCs. `--include` defaults to the major properties below.
The effective selection is:

```text
(detected properties ∪ include) − exclude
```

| EPC | Default include property |
| --- | --- |
| `0x80` | Operation state |
| `0x84` | Instantaneous power |
| `0x85` | Cumulative energy |
| `0x88` | Fault state |
| `0xA0` | Fan speed setting |
| `0xB0` | Operation mode |
| `0xB3` | Target temperature |
| `0xBB` | Room temperature |
| `0xBE` | Outdoor temperature |

If the map times out, returns a negative response, is empty, or cannot be decoded,
the detected set is empty; included properties are still queried. The exporter
does not brute-force all EPCs. List and bitmap maps are both supported.

```sh
# Detect all advertised properties, add the default major properties, omit identifiers.
./echonet-lite-exporter --exclude 0x83,0x8D
# Collect exactly room temperature: no property-map request.
./echonet-lite-exporter --detect=false --include 0xBB
# Collect only advertised properties, with no extra includes.
./echonet-lite-exporter --include ''
# Keep detection, but replace the default includes with a custom additional set.
./echonet-lite-exporter --include 0xBB,0xBE --exclude 0xBE
```

An explicit `--include` replaces the default include set, not detected properties.
`--exclude` always wins. Values are hexadecimal, case-insensitive, with optional
`0x` prefixes; `--include ''` sets the include set to empty. To collect only an
explicit include list, use `--detect=false` as well.

`--detect` controls **property detection**, independently of appliance discovery.
Using `--target` disables appliance discovery but leaves property detection on.
The initial `0x9F` metadata request is outside the property filter when detection
is enabled; `--detect=false` disables that metadata request entirely. `--exclude`
also applies to explicitly included/default major properties.

Identity metadata is queried independently of property detection and value filters. Those responses, including failures, are reused when the same properties
are selected for value collection; a property is read at most once per device
per cycle.

Queries use only Get (`0x62`); the exporter never changes appliance settings.
Individual timeouts, negative responses, and socket errors do not stop the other
properties. `--timeout` defaults to `1s` and `--request-delay` to `100ms`. Duration flags
accept Go duration strings such as `500ms`, `2s`, and `1m`.
Collection is serial to avoid flooding appliances. The interval defaults to 60
seconds; when a collection takes longer, the next cycle starts after completion,
without overlapping. An unavailable device can still take roughly ten seconds per fallback
collection with default timeouts. Narrow `--include` or adjust `--timeout`
when necessary.

## Output

- `http://127.0.0.1:9806/metrics`: Prometheus text exposition.
- `http://127.0.0.1:9806/properties`: latest full raw collection as JSON, including
  unknown and manufacturer-specific properties, statuses, and collection times.
- `./echonet-lite-exporter --inspect`: discover and collect once, print the same JSON,
  and exit. An empty JSON array means no air conditioners were discovered.

All selected EPCs are read. For identified devices, each attempted property has
an `echonet_property_read_success{device,eoj,epc}` metric. This indicates a nonempty
successful response, not whether its value is a valid physical measurement.
Decoded measurements currently cover operation, fault, mode, target/room/outdoor
temperature, instantaneous power, and cumulative energy. Unknown encodings are
available as raw bytes in JSON; they are not guessed into numeric measurements.
Reserved, out-of-range, and invalid-length values are omitted from decoded
metrics. Cumulative energy is exposed in joules as a gauge because devices may
reset it independently.

Scrapes read an in-memory snapshot and do not trigger appliance queries. A new
collection replaces the snapshot, so failed properties do not retain old values.
`echonet_collection_success` is 1 only when at least one device was collected,
discovery did not fail, every device has an identity, and every selected property
returned a nonempty successful Get response. `echonet_device_collection_success`
reports the same read criteria per identified device. A partial failure sets
success to 0 while preserving other successfully collected measurements.
Reserved or invalid physical measurements are still omitted independently of
whether their Get request succeeded.

Failures include their operation, address, object code, EPC, and cause in stderr
logs and the JSON property `error` field. Map detection failures use
`property_map_error`; identity failures use `identity_error`. A successful
fallback collection can have success=1 with map_available=false. Cached failures
are logged once per property per device per cycle; intentional cancellation is
not logged as a read failure. Error text and raw values are never metric labels.

Discovery failures keep collecting previously known endpoints and retry discovery
at the next collection interval. The cycle remains unsuccessful until discovery
recovers. `echonet_last_collection_timestamp_seconds` records the latest completed
attempt, including failures; it is not a last-success timestamp. Use
`echonet_devices`, `echonet_property_read_success`, and
`echonet_property_map_available` to locate the failure.

HTTP defaults to loopback. `--listen 0.0.0.0` allows a separate Prometheus to
connect. Neither endpoint has authentication or TLS; keep it on a trusted network.
The raw JSON/inspect output can include device identifiers and installation
metadata. Do not commit real output or home IP addresses to a public repository.

## Container

```sh
docker build -t echonet-lite-exporter .
docker run --rm --network host echonet-lite-exporter --interface LAN_INTERFACE
```

Host networking on Linux is the straightforward option for multicast discovery.
Other container environments must provide working multicast/LAN access; ordinary
HTTP port publishing alone is insufficient for discovery. Manual unicast targets
can be used if the container network permits UDP requests and replies. Native
binary execution is an alternative to container networking. Root is not required.
The image binds HTTP on all interfaces by default; restrict network access.

## Prometheus

```yaml
scrape_configs:
  - job_name: echonet
    static_configs:
      - targets: ['exporter-host:9806']
```

Measurement labels use a resolved device identity and object code, while IP
addresses remain connection endpoints. Choose identity sources in priority order:

```sh
# Default: first usable source wins.
./echonet-lite-exporter --identity-sources=identification_number,serial_number,ip_address
# Require a device identifier; never silently use the IP address.
./echonet-lite-exporter --identity-sources=identification_number,serial_number
# Use the current IP address as identity.
./echonet-lite-exporter --identity-sources=ip_address
```

| Source | Identity |
| --- | --- |
| `identification_number` | EPC `0x83`, manufacturer-assigned 17-byte `0xFE` form; unset/random forms are ignored |
| `serial_number` | EPC `0x8D`, scoped by manufacturer (`0x8A`) and product (`0x8C`); all three must be readable and valid |
| `ip_address` | Current endpoint IPv4; history splits if DHCP changes it |

Sources are attempted left to right, stopping at the first success. Unknown or
empty source lists are rejected. `echonet_device_info{device,eoj,address}` exposes
the current address separately from measurements.
If every configured source fails, the exporter retains raw collection output,
reports `echonet_device_identity_available{address,eoj}=0`, and omits device
measurement series rather than merging unidentified devices or inventing an IP
fallback. The JSON `identity.id` is empty in this case.

Regular device metrics use `device` and `eoj` labels; per-property read success
also uses `epc`. Current addresses appear on `device_info`,
and identity availability uses `address,eoj`. Prometheus adds `job` and `instance`
for the scrape target (the exporter, not an air conditioner). Property values are
samples or raw JSON data, not labels.

With a consistent identifier, measurement series survive IP changes. Rediscovery
updates endpoints; manually configured targets must be updated when their address
changes. Switching the selected source changes the identity and creates new
series. Identifier persistence across a factory reset or adapter replacement
depends on the appliance.

## Development

```sh
go test -race ./...
go vet ./...
```

CI runs tests on Linux, macOS, and Windows and builds the container. These checks use
simulated protocol responses; real LAN compatibility depends on the appliance
and network. Protocol references: [ECHONET Lite specification](https://echonet.jp/spec_v114_lite/)
and [device object definitions](https://echonet.jp/spec_object_r/).
