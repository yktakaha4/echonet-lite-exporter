# echonet-lite-exporter

A simple, read-only Prometheus exporter for ECHONET Lite home air conditioners.

- Single executable, using only the Go standard library.
- Automatic LAN discovery and stable device IDs across DHCP address changes.
- Collects appliance state, temperatures, power, and energy without changing settings.

## Quick start

Build with Go 1.26 or later, then run:

```sh
CGO_ENABLED=0 go build -o echonet-lite-exporter .
./echonet-lite-exporter
```

By default, the exporter discovers air conditioners on the LAN and collects the
properties advertised by each device. UDP port 3610 must be available and LAN
multicast must work. On hosts with multiple interfaces, select the LAN interface:

```sh
./echonet-lite-exporter --interface LAN_INTERFACE
```

| Endpoint | Output |
| --- | --- |
| `http://127.0.0.1:9806/metrics` | Prometheus metrics |
| `http://127.0.0.1:9806/properties` | Latest raw property values and errors as JSON |

## Options

| Option | Default | Description |
| --- | --- | --- |
| `--target IPv4[/EOJ]` | Automatic discovery | Read a specific device; repeat for multiple devices. Default EOJ: `013001`. Disables device discovery. |
| `--interface NAME_OR_IP` | OS-selected; uses `--bind` if set to a specific address | LAN interface name or local IPv4 address. |
| `--bind ADDRESS` | `0.0.0.0` | Local UDP bind address; also selects the multicast interface unless `--interface` is supplied. |
| `--udp-port PORT` | `3610` | Local UDP listening port. Standards-compliant peers send replies to port 3610. |
| `--properties auto\|EPC_LIST` | `auto` | Collect only properties in the Get property map, or an explicit list without querying the map. |
| `--fallback-properties EPC_LIST` | `80,88,8F,A0,B0,B3,BB` | Used only when automatic property detection fails. An empty string disables fallback. |
| `--exclude EPC_LIST` | Empty | Exclude properties from either selection mode. Identity and detection metadata are queried independently. |
| `--identity-sources SOURCE_LIST` | `identification_number,serial_number,ip_address` | Device ID sources in priority order; use the first usable value. |
| `--interval DURATION` | `1m` | Collection interval; cycles never overlap. |
| `--discovery-interval DURATION` | `5m` | Interval between device discovery passes. Ignored with `--target`. |
| `--timeout DURATION` | `20s` | Response timeout for each request. |
| `--request-delay DURATION` | `100ms` | Minimum interval between requests. |
| `--listen ADDRESS` | `127.0.0.1` | HTTP bind address. Use `0.0.0.0` for a separate Prometheus host. |
| `--port PORT` | `9806` | HTTP listening port. |
| `--inspect` | `false` | Collect once, print raw JSON, and exit without starting HTTP. |
| `--help` | — | Show command-line help and exit. |

EPC is a property code; EOJ identifies an appliance object. EPC lists are
comma-separated hexadecimal codes, with optional `0x` prefixes.
Durations use Go syntax, such as `500ms`, `20s`, or `1m`.

Automatic mode falls back only if the property map is missing, empty, or invalid;
it never combines detected and fallback properties. `--exclude` applies last.
Identity sources determine the `device` label. IP-based identity splits history
when the IP changes; omit `ip_address` to require a stable device identifier.

```sh
# Read only operation state, target temperature, and room temperature.
./echonet-lite-exporter --properties=0x80,0xB3,0xBB
# Read a fixed target without allowing IP-based identity.
./echonet-lite-exporter --target=192.0.2.10 --identity-sources=identification_number,serial_number
```

`192.0.2.10` is a placeholder. Explicit targets must be updated if their IP changes.
Discovery sends two queries and waits up to `--timeout` for each (40 seconds by
default). Unicast replies end the wait early. Slow or unreachable devices can
extend a collection beyond `--interval`.

## Container

```sh
docker run --rm --network host ghcr.io/yktakaha4/echonet-lite-exporter:1.0.0 --interface LAN_INTERFACE
```

Images for `linux/amd64` and `linux/arm64` are published after main-branch tests
succeed. Releases use semantic version tags such as `1.0.0`; full commit SHA tags
are also available for each main-branch build. Pin the image digest in deployments.
To build locally, run
`docker build -t echonet-lite-exporter .`.

Linux host networking provides LAN access for multicast discovery. Other networks
must support the required UDP traffic; HTTP port publishing alone is insufficient.
The image runs without root and binds HTTP to `0.0.0.0` by default.

## Prometheus

```yaml
scrape_configs:
  - job_name: echonet
    static_configs:
      - targets: ['exporter-host:9806']
```

Scrapes use the latest snapshot and do not trigger appliance requests. Measurements
use `device` and `eoj` labels; the current IP is exposed separately on
`echonet_device_info`. This info metric also carries `installation_location` (a
lowercase, two-digit hex code from EPC 0x81) and `product_code` (printable ASCII
from EPC 0x8C, without trailing NUL/space padding). Missing, failed or invalid
metadata reads produce empty labels. Location codes with bit 7 set are user-defined;
room names should be assigned by the consumer, not inferred by the exporter.
These labels use already selected properties and do not trigger extra reads or
change measurement labels. Unknown properties remain available in JSON.
`echonet_collection_success` is 1 when at least one device is identified and all
selected reads succeed without a discovery error. Failed reads omit their old
measurements and include their cause in JSON and stderr logs.

HTTP has no authentication or TLS; expose it only on a trusted network. Raw JSON
can contain device identifiers and installation metadata.

## Specification references

- [ECHONET Lite v1.14, Part 2][el-spec], sections 1.2, 3.2, and 6.11.1: IPv4
  multicast discovery, UDP port 3610, frame format, and node instance lists.
- [Appendix Release R rev.4][object-spec], superclass and section 3.2.1: device
  identity, list/bitmap property maps, and home air conditioner property encodings.
- [Home air conditioner / HEMS controller AIF v1.10][ac-aif], section 2.3,
  tables 2-3/2-4: the seven required Get monitoring properties used as fallback;
  section 2.4.2, table 2-5: the default response timeout of at least 20 seconds.

The exporter supports IPv4 UDP polling of home air conditioners. It does not
implement a complete ECHONET Lite node and is not ECHONET Lite / AIF certified.
It omits incoming Get handling, its own node/controller properties, startup
notifications, unsolicited notification handling, setting changes, IPv6, and TCP.

## Development

```sh
go test -race ./...
go vet ./...
```

CI tests Linux, macOS, Windows, and both container architectures. Publication
runs only for pushes to `main`, after all tests and image checks succeed.
To release, update `VERSION` to a new stable semantic version (for example,
`1.0.1`) in a pull request and merge it into `main`. After tests and container
checks pass, CI publishes the versioned multi-platform image and creates a
GitHub Release with a matching `v`-prefixed Git tag and generated release notes.
Start versioning at `1.0.0`; use patch versions for fixes, minor versions for
backward-compatible additions, and major versions for breaking changes.
Merges without a `VERSION` change publish only the commit SHA image.
Existing release tags cannot be reused for another commit.

New GHCR packages initially default to private; maintainers must set package
visibility to Public before anonymous pulls work.

[el-spec]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/ECHONET_lite_V1_14_jp/ECHONET-Lite_Ver.1.14%2802%29.pdf
[object-spec]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/Release/Release_R/Appendix_Release_R_r4.pdf
[ac-aif]: https://echonet.jp/wp/wp-content/uploads/pdf/General/Standard/AIF/ac/ac_aif_ver1.10.pdf

## Dependency updates

Dependency updates are temporarily paused. All packages are disabled by the last
package rule in [`.github/renovate.json5`](.github/renovate.json5). Existing PRs
and branches are retained with `pruneStaleBranches: false`; vulnerability update
PRs are also paused. GitHub vulnerability alerts remain unchanged. To resume,
remove the last pause rule, restore `vulnerabilityAlerts.enabled: true`, and remove
`pruneStaleBranches: false`. Do not set repository-level `enabled: false`, which
can close existing PRs and delete their branches.

When resumed, the official [Mend Renovate App](https://github.com/apps/renovate)
updates Go, Docker, and GitHub Actions. Install it for this repository and enable Dependency
Updates and Automated PRs, with Silent mode off in the Mend portal.
[`.github/renovate.json5`](.github/renovate.json5) schedules new PRs before
09:00 JST on Mondays, with existing branch updates restricted to that schedule
by `updateNotScheduled: false`. Renovate squash-merges major/minor/patch updates
after seven days from release, successful CI, and rebasing onto the current main.
Digest and pin updates require manual review and rebase only when they conflict.
Set the version update rule's `automerge` to `false` to stop automatic merging. No custom App, private key, or merge workflow is needed.

Go and Dockerfile updates also bump `VERSION` by one patch using Renovate's
`bumpVersions`, so merging them runs the existing release workflow. Review
compatibility changes against the version policy in `AGENTS.md` and adjust the
release version if needed. Actions-only updates leave `VERSION` unchanged.
Renovate configuration validation runs only when its configuration or validation
workflow changes. These settings do not change `VERSION` or the runtime.
