# Reference

[Usage and options](../README.md#options)

## Property definitions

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

## Collection and metrics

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

## Device identity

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


## Container publication

The `Test and publish` workflow builds and starts each architecture on a native
runner. It publishes those exact images under full commit-SHA tags and combines
them into a multi-platform index; publication does not rebuild the images. PRs
and other branches run the checks without registry credentials or publication.
The workflow uses its repository-scoped `GITHUB_TOKEN`, not a separate PAT.

New GHCR packages are private initially. After the first successful publication,
a repository owner must change the package visibility to **Public** in its
package settings before anonymous pulls work. Verify an unauthenticated pull
before using the image on another host. See [GitHub's container registry
instructions](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry).

[el-spec]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/ECHONET_lite_V1_14_jp/ECHONET-Lite_Ver.1.14%2802%29.pdf
[object-spec]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/Release/Release_R/Appendix_Release_R_r4.pdf
[ac-aif]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/AIF/ac/ac_aif_ver1.10.pdf
