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

`--properties=auto` is the default. It reads the Get property map (`0x9F`)
and collects only the advertised properties. On a missing, empty, or malformed
map, it uses `--fallback-properties` instead. Detected and fallback properties
are never combined. List and bitmap property maps follow the superclass
property-map definitions in [Appendix Release R rev.4][object-spec].

```sh
# Automatic property detection (default).
./echonet-lite-exporter --properties=auto
# Read exactly these properties without querying the property map.
./echonet-lite-exporter --properties=0x80,0xB3,0xBB
# Override the fallback used only when automatic detection fails.
./echonet-lite-exporter --fallback-properties=0x80,0xBB
# Disable fallback, or exclude properties from either selection mode.
./echonet-lite-exporter --fallback-properties=''
./echonet-lite-exporter --exclude=0x83,0x8D
```

`--exclude` always wins. EPC lists are hexadecimal, case-insensitive, with
optional `0x` prefixes. An explicit `--properties` list must be nonempty.
`--fallback-properties` has no effect when an explicit list is used.

The default fallback contains seven monitoring properties whose Get support is
mandatory in [home air conditioner AIF v1.10, section 2.3, tables 2-3 and 2-4][ac-aif]:

| EPC | Default fallback property |
| --- | --- |
| `0x80` | Operation state |
| `0x88` | Fault state |
| `0x8F` | Power saving setting |
| `0xA0` | Fan speed setting |
| `0xB0` | Operation mode |
| `0xB3` | Target temperature |
| `0xBB` | Room temperature |

Instantaneous power (`0x84`), cumulative energy (`0x85`), and outdoor air
temperature (`0xBE`) are optional in the [object definitions][object-spec], so
they are not fallback defaults. Auto mode collects them when advertised, and
explicit lists can request them. An implemented property can still return an
unavailable measurement; outdoor air temperature is not an internal component
temperature of the outdoor unit.

Appliance discovery and property detection are independent: `--target` disables
appliance discovery but leaves `--properties=auto` in effect. Identity metadata
is queried independently of value filters. Responses, including failures, are
reused within each device collection, so a property is read at most once per
cycle. Get (`0x62`) requests are defined by [ECHONET Lite Part 2][el-spec]; this
exporter does not send setting changes.

`--timeout` defaults to `20s`, following the response-wait timer of at least
20 seconds in [AIF v1.10, section 2.4.2, table 2-5][ac-aif]. A unicast response ends the
wait early. Discovery waits for multiple responders and uses two full timeout
windows (40 seconds with the default). `--request-delay` defaults to `100ms`. Duration flags accept Go
strings such as `500ms`, `20s`, and `1m`. Collection is serial and runs every
60 seconds; if requests take longer, the next cycle waits for completion rather
than overlapping. An unreachable target can therefore extend a cycle beyond
its configured interval.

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
temperature, fan speed setting, power saving, instantaneous power, and cumulative energy. Unknown encodings are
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

CI runs tests on Linux, macOS, and Windows and builds the container. These checks
use simulated protocol responses; real LAN compatibility depends on the appliance
and network.

## Protocol scope

This exporter implements IPv4 UDP polling, not a complete HEMS controller or
an ECHONET Lite / AIF certified implementation. The supported exchanges are:

- Discover general nodes by sending Get for the node profile `0EF001` instance
  list (`0xD6`) to `224.0.23.0:3610` (Part 2, sections 1.2 and 6.11.1).
  Select home air conditioner objects `0130`, instances `01` through `7F`
  (Part 2, section 3.2.4; Appendix, section 3.2.1).
- Send Format 1 Get requests from controller object `05FF01`; match replies by
  transaction ID, destination object, requested property, and source object.
  Unicast reads also match the source IP. The UDP source port is not fixed by
  the specification and is not used to reject replies (Part 2, sections 1.2
  and 3.2).
- Handle Get responses (`0x72`) and unavailable responses (`0x52`); read the Get
  property map (`0x9F`) before automatic property selection.

The exporter does not yet expose its own node profile or controller properties,
answer incoming Get requests, announce its instance list at startup/address
changes (`0xD5`), or process unsolicited notifications / acknowledge INFC.
These are gaps relative to a complete ECHONET Lite node, separate from the
choice to omit appliance setting changes. See Part 2, sections 4.2, 4.3.1,
and 6.11.1, and AIF section 2.1. It also omits IPv6 and TCP. Interoperability
checks here cover polling and discovery, not full protocol conformance.

## Specification references

- [ECHONET Lite v1.14, Part 2][el-spec]: Get requests, UDP port `3610`, and IPv4
  multicast address `224.0.23.0`.
- [Appendix Release R rev.4][object-spec]: the superclass identification number
  (`0x83`), manufacturer/product/serial properties, property maps, and section
  3.2.1 home air conditioner properties. The stable-identity policy accepts the
  manufacturer-assigned `0xFE` identifier form; it does not assume random-number
  identifiers survive restarts. Serial numbers are scoped by manufacturer and
  product as an exporter policy.
- [Home air conditioner / HEMS controller AIF v1.10][ac-aif]: section 2.3,
  tables 2-3/2-4 guide the fallback defaults; section 2.4.2, table 2-5 guides the
  default response timeout. Neither required Get support nor a readable property
  map guarantees a currently available physical measurement.

[el-spec]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/ECHONET_lite_V1_14_jp/ECHONET-Lite_Ver.1.14%2802%29.pdf
[object-spec]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/Release/Release_R/Appendix_Release_R_r4.pdf
[ac-aif]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/AIF/ac/ac_aif_ver1.10.pdf
