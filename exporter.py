#!/usr/bin/env python3
"""Dependency-free, read-only ECHONET Lite Prometheus exporter."""
import argparse
import ipaddress
import json
import logging
import math
import socket
import struct
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

LOG = logging.getLogger('echonet-lite-exporter')
CONTROLLER = bytes.fromhex('05ff01')
NODE = bytes.fromhex('0ef001')
GROUP = '224.0.23.0'
ALL_PROPERTIES = frozenset(range(0x80, 0x100))
DEFAULT_INCLUDE = frozenset({0x80, 0x84, 0x85, 0x88, 0xA0, 0xB0, 0xB3, 0xBB, 0xBE})


def epcs(value):
    if not value.strip():
        return set()
    try:
        result = {int(x.strip(), 16) for x in value.split(',')}
        if not result or not result <= ALL_PROPERTIES:
            raise ValueError()
        return result
    except ValueError as exc:
        raise argparse.ArgumentTypeError('expected comma-separated hex EPCs, 0x80..0xFF') from exc


def property_map(value):
    if not value:
        raise ValueError('empty property map')
    count = value[0]
    if count == 0:
        raise ValueError('empty property map')
    if count < 16:
        if len(value) != count + 1:
            raise ValueError('invalid property list length')
        result = set(value[1:])
    else:
        if len(value) != 17:
            raise ValueError('invalid property bitmap length')
        result = {0x80 + bit * 16 + column for column, byte in enumerate(value[1:])
                  for bit in range(8) if byte & (1 << bit)}
    if len(result) != count or not result <= ALL_PROPERTIES:
        raise ValueError('invalid property map contents')
    return result


def select_properties(mapped, include, exclude, detect=True):
    included = DEFAULT_INCLUDE if include is None else include
    detected = mapped if detect and mapped is not None else set()
    return sorted((detected | included) - exclude)


def parse_frame(data):
    if len(data) < 12 or data[:2] != b'\x10\x81':
        raise ValueError('invalid ECHONET Lite header')
    offset, props = 12, {}
    for _ in range(data[11]):
        if offset + 2 > len(data):
            raise ValueError('truncated property header')
        epc, size = data[offset:offset + 2]
        offset += 2
        if offset + size > len(data) or epc in props:
            raise ValueError('invalid property payload')
        props[epc] = data[offset:offset + size]
        offset += size
    if offset != len(data):
        raise ValueError('trailing frame data')
    return int.from_bytes(data[2:4], 'big'), data[4:7], data[7:10], data[10], props


class Client:
    def __init__(self, bind='0.0.0.0', interface=None, port=3610, timeout=1.0, delay=0.1):
        self.socket = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.socket.bind((bind, port))
        if interface:
            self.socket.setsockopt(socket.IPPROTO_IP, socket.IP_MULTICAST_IF,
                                   socket.inet_aton(interface))
        self.socket.setsockopt(socket.IPPROTO_IP, socket.IP_MULTICAST_TTL, 1)
        membership = socket.inet_aton(GROUP) + socket.inet_aton(interface or bind)
        self.socket.setsockopt(socket.IPPROTO_IP, socket.IP_ADD_MEMBERSHIP, membership)
        self.timeout, self.delay, self.tid = timeout, delay, 0
        self.last_request = 0.0

    def close(self):
        self.socket.close()

    def get(self, address, eoj, epc, discovery=False):
        time.sleep(max(0, self.delay - (time.monotonic() - self.last_request)))
        self.tid = (self.tid + 1) & 0xFFFF
        frame = b'\x10\x81' + struct.pack('!H', self.tid) + CONTROLLER + eoj
        frame += bytes([0x62, 1, epc, 0])  # Get only; never Set.
        self.socket.sendto(frame, (address, 3610))
        self.last_request = time.monotonic()
        deadline = time.monotonic() + self.timeout
        responses = []
        while time.monotonic() < deadline:
            self.socket.settimeout(max(0.001, deadline - time.monotonic()))
            try:
                data, peer = self.socket.recvfrom(4096)
            except socket.timeout:
                break
            try:
                tid, source, target, esv, props = parse_frame(data)
            except ValueError:
                continue
            if tid != self.tid or target != CONTROLLER or epc not in props:
                continue
            if esv not in (0x72, 0x52) or peer[1] != 3610:
                continue
            if discovery:
                if source[:2] != NODE[:2]:
                    continue
            elif peer[0] != address or source != eoj:
                continue
            responses.append((peer[0], esv, props[epc]))
            if not discovery:
                break
        return responses

    def discover(self):
        devices = set()
        # Repeat once: UDP discovery may lose individual appliance responses.
        for _ in range(2):
            for address, esv, data in self.get(GROUP, NODE, 0xD6, discovery=True):
                if esv != 0x72 or not data or len(data) != 1 + 3 * data[0]:
                    continue
                for offset in range(1, len(data), 3):
                    eoj = data[offset:offset + 3]
                    if eoj[:2] == b'\x01\x30' and eoj[2] != 0:
                        devices.add((address, eoj))
        return devices


def collect_device(client, address, eoj, include=None, exclude=frozenset(), detect=True):
    mapped = None
    try:
        response = client.get(address, eoj, 0x9F) if detect else []
        if response and response[0][1] == 0x72:
            mapped = property_map(response[0][2])
    except (OSError, ValueError):
        pass
    result = {'address': address, 'eoj': eoj.hex(), 'map_available': mapped is not None,
              'properties': {}, 'timestamp': time.time()}
    for epc in select_properties(mapped, include, exclude, detect):
        try:
            response = client.get(address, eoj, epc)
            if not response:
                status, value = 'timeout', b''
            elif response[0][1] != 0x72 or not response[0][2]:
                status, value = 'unavailable', b''
            else:
                status, value = 'ok', response[0][2]
        except OSError:
            status, value = 'error', b''
        result['properties'][f'{epc:02X}'] = {'status': status, 'value': value.hex()}
    result['timestamp'] = time.time()
    return result


# name, help, data length, converter. Unknown/manufacturer-specific data remains
# available to --inspect, rather than guessing units or encoding it as a number.
METRICS = {
    0x80: ('operation', 'Operation state (1 on, 0 off).', 1,
           lambda b: {0x30: 1, 0x31: 0}.get(b[0])),
    0x88: ('fault', 'Fault state (1 fault, 0 no fault).', 1,
           lambda b: {0x41: 1, 0x42: 0}.get(b[0])),
    0xB0: ('operation_mode', 'ECHONET Lite operation mode code.', 1,
           lambda b: b[0] if b[0] in range(0x40, 0x46) else None),
    0xB3: ('target_temperature_celsius', 'Configured temperature in degrees Celsius.', 1,
           lambda b: b[0] if b[0] <= 50 else None),
    0xBB: ('room_temperature_celsius', 'Room temperature in degrees Celsius.', 1,
           lambda b: int.from_bytes(b, 'big', signed=True) if b[0] not in (0x7E, 0x7F, 0x80) else None),
    0xBE: ('outdoor_temperature_celsius', 'Outdoor temperature in degrees Celsius.', 1,
           lambda b: int.from_bytes(b, 'big', signed=True) if b[0] not in (0x7E, 0x7F, 0x80) else None),
    0x84: ('power_watts', 'Measured instantaneous power in watts.', 2,
           lambda b: int.from_bytes(b, 'big') if int.from_bytes(b, 'big') <= 0xFFFD else None),
    0x85: ('energy_joules', 'Cumulative measured energy in joules.', 4,
           lambda b: int.from_bytes(b, 'big') * 3600 if int.from_bytes(b, 'big') <= 999999999 else None),
}


def escape(value):
    return str(value).replace('\\', '\\\\').replace('\n', '\\n').replace('"', '\\"')


def render_metrics(snapshot, last_cycle, cycle_ok):
    lines = ['# HELP echonet_collection_success Whether the most recent collection cycle completed.',
             '# TYPE echonet_collection_success gauge', f'echonet_collection_success {int(cycle_ok)}',
             '# HELP echonet_last_collection_timestamp_seconds Last completed collection cycle.',
             '# TYPE echonet_last_collection_timestamp_seconds gauge',
             f'echonet_last_collection_timestamp_seconds {last_cycle}']
    lines.extend(['# HELP echonet_devices Number of devices in the latest collection.',
                  '# TYPE echonet_devices gauge', f'echonet_devices {len(snapshot)}'])
    emitted = set()

    def emit(name, help_text, labels, value):
        name = 'echonet_' + name
        if name not in emitted:
            lines.extend([f'# HELP {name} {help_text}', f'# TYPE {name} gauge'])
            emitted.add(name)
        label_text = ','.join(f'{k}="{escape(v)}"' for k, v in labels.items())
        lines.append(f'{name}{{{label_text}}} {value}')

    for device in snapshot:
        labels = {'device': device['address'], 'eoj': device['eoj']}
        emit('property_map_available', 'Whether the Get property map was readable.', labels,
             int(device['map_available']))
        emit('device_last_collection_timestamp_seconds', 'Last collection of this device.', labels,
             device['timestamp'])
        for code, prop in device['properties'].items():
            plabels = dict(labels, epc='0x' + code)
            emit('property_read_success', 'Whether a property returned a nonempty Get response.',
                 plabels, int(prop['status'] == 'ok'))
            epc = int(code, 16)
            if prop['status'] != 'ok' or epc not in METRICS:
                continue
            name, help_text, size, converter = METRICS[epc]
            value = bytes.fromhex(prop['value'])
            if len(value) == size:
                number = converter(value)
                if number is not None:
                    emit(name, help_text, labels, number)
    return '\n'.join(lines) + '\n'


class Exporter:
    def __init__(self, client, targets, include, exclude, interval, discovery_interval, detect=True):
        self.client, self.targets = client, targets
        self.include, self.exclude, self.detect = include, exclude, detect
        self.interval, self.discovery_interval = interval, discovery_interval
        self.snapshot, self.last_cycle, self.cycle_ok = [], 0, False
        self.lock = threading.Lock()
        self.stop = threading.Event()

    def run(self):
        devices, next_discovery = set(self.targets), 0.0
        while not self.stop.is_set():
            start = time.monotonic()
            try:
                if not self.targets and start >= next_discovery:
                    devices = self.client.discover()
                    next_discovery = start + self.discovery_interval
                fresh = [collect_device(self.client, address, eoj, self.include, self.exclude, self.detect)
                         for address, eoj in sorted(devices)]
                with self.lock:
                    self.snapshot, self.last_cycle, self.cycle_ok = fresh, time.time(), True
            except OSError as exc:
                LOG.warning('Collection cycle failed: %s', exc)
                with self.lock:
                    self.snapshot, self.cycle_ok = [], False
            self.stop.wait(max(0, self.interval - (time.monotonic() - start)))


def target(value):
    try:
        address, sep, obj = value.partition('/')
        ipaddress.IPv4Address(address)
        eoj = bytes.fromhex(obj if sep else '013001')
        if len(eoj) != 3 or eoj[:2] != b'\x01\x30' or eoj[2] == 0:
            raise ValueError()
        return address, eoj
    except ValueError as exc:
        raise argparse.ArgumentTypeError('expected IPv4[/013001] for a home air conditioner') from exc


def positive(value):
    number = float(value)
    if not math.isfinite(number) or number <= 0:
        raise argparse.ArgumentTypeError('expected a positive finite number')
    return number


def boolean(value):
    if value.lower() in ('true', 'false'):
        return value.lower() == 'true'
    raise argparse.ArgumentTypeError('expected true or false')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--target', action='append', type=target, default=[], help='IPv4[/EOJ]; repeatable; disables discovery')
    parser.add_argument('--interface', help='local IPv4 address for multicast')
    parser.add_argument('--bind', default='0.0.0.0', help='UDP bind IPv4 address')
    parser.add_argument('--udp-port', type=int, default=3610)
    parser.add_argument('--detect', type=boolean, default=True, metavar='{true,false}',
                        help='detect properties from Get map (default: true); independent of device discovery')
    parser.add_argument('--include', type=epcs, default=DEFAULT_INCLUDE,
                        help='comma-separated hex EPCs added to detected properties; default: major properties; empty string disables includes')
    parser.add_argument('--exclude', type=epcs, default=set(), help='comma-separated hex EPCs; always takes precedence')
    parser.add_argument('--interval', type=positive, default=60)
    parser.add_argument('--discovery-interval', type=positive, default=300)
    parser.add_argument('--timeout', type=positive, default=1)
    parser.add_argument('--request-delay', type=positive, default=0.1)
    parser.add_argument('--listen', default='127.0.0.1', help='HTTP bind address')
    parser.add_argument('--port', type=int, default=9806)
    parser.add_argument('--inspect', action='store_true', help='collect once and print ALL raw properties as JSON; may contain device identifiers')
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO)
    client = Client(args.bind, args.interface, args.udp_port, args.timeout, args.request_delay)
    try:
        if args.inspect:
            devices = set(args.target) or client.discover()
            print(json.dumps([collect_device(client, address, eoj, args.include, args.exclude, args.detect)
                              for address, eoj in sorted(devices)], indent=2))
            return
        exporter = Exporter(client, args.target, args.include, args.exclude,
                            args.interval, args.discovery_interval, args.detect)

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                if self.path not in ('/metrics', '/properties'):
                    self.send_error(404)
                    return
                with exporter.lock:
                    if self.path == '/properties':
                        body = json.dumps(exporter.snapshot).encode()
                    else:
                        body = render_metrics(exporter.snapshot, exporter.last_cycle,
                                              exporter.cycle_ok).encode()
                self.send_response(200)
                self.send_header('Content-Type', 'application/json' if self.path == '/properties'
                                 else 'text/plain; version=0.0.4; charset=utf-8')
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        server = ThreadingHTTPServer((args.listen, args.port), Handler)
        worker = threading.Thread(target=exporter.run, daemon=True)
        worker.start()
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            pass
        finally:
            exporter.stop.set()
            server.server_close()
            worker.join(timeout=2)
    finally:
        client.close()


if __name__ == '__main__':
    main()
