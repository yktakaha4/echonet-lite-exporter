import socket
import struct
import threading
import unittest
from unittest.mock import Mock, patch

import exporter as ex


class PropertyTests(unittest.TestCase):
    def test_list_and_bitmap(self):
        self.assertEqual(ex.property_map(bytes.fromhex('0380b3bb')), {0x80, 0xB3, 0xBB})
        properties = set(range(0x80, 0x100, 2))
        bitmap = bytearray(17)
        bitmap[0] = len(properties)
        for epc in properties:
            bitmap[1 + (epc & 15)] |= 1 << ((epc >> 4) - 8)
        self.assertEqual(ex.property_map(bitmap), properties)

    def test_reject_malformed_maps(self):
        for raw in ('', '00', '028080', '0180ff', '017f', '10ff'):
            with self.subTest(raw=raw), self.assertRaises(ValueError):
                ex.property_map(bytes.fromhex(raw))

    def test_selection(self):
        self.assertEqual(ex.select_properties({0x80, 0xBB}, set(), {0x80}), [0xBB])
        self.assertEqual(ex.select_properties(None, None, set()),
                         [0x80, 0x84, 0x85, 0x88, 0xA0, 0xB0, 0xB3, 0xBB, 0xBE])
        # Include adds to detected properties, including omitted properties.
        self.assertEqual(ex.select_properties({0x80}, {0xBB, 0xBE}, {0xBE}), [0x80, 0xBB])
        self.assertEqual(ex.select_properties(None, {0xBB}, {0xBB}), [])

    def test_detection_disabled_skips_map_and_collects_only_include(self):
        client = Mock()
        client.get.return_value = [('127.0.0.1', 0x72, b'\x15')]
        result = ex.collect_device(client, '127.0.0.1', b'\x01\x30\x01',
                                   {0xBB, 0xBE}, {0xBE}, detect=False)
        self.assertEqual(set(result['properties']), {'BB'})
        self.assertEqual([call.args[2] for call in client.get.call_args_list], [0xBB])

    def test_default_is_detected_union_major_properties(self):
        self.assertEqual(set(ex.select_properties({0xF6}, None, set())),
                         {0xF6, 0x80, 0x84, 0x85, 0x88, 0xA0, 0xB0, 0xB3, 0xBB, 0xBE})
        self.assertEqual(ex.select_properties({0xF6}, set(), set()), [0xF6])
        self.assertEqual(ex.select_properties({0xF6}, set(), set(), detect=False), [])

    def test_invalid_filters(self):
        for value in ('garbage', '0x79', '0x100', '80,'):
            with self.subTest(value=value), self.assertRaises(Exception):
                ex.epcs(value)
        self.assertEqual(ex.epcs('0x80, BB,bb'), {0x80, 0xBB})
        self.assertEqual(ex.epcs(''), set())

    def test_map_failure_uses_major_properties_and_continues_after_timeout(self):
        client = Mock()
        def response(addr, eoj, epc):
            return [] if epc in (0x9F, 0x84) else [(addr, 0x72, b'\x31')]
        client.get.side_effect = response
        result = ex.collect_device(client, '127.0.0.1', bytes.fromhex('013001'), exclude={0x85})
        self.assertFalse(result['map_available'])
        self.assertEqual(len(result['properties']), 8)
        self.assertNotIn('85', result['properties'])
        self.assertNotIn('FF', result['properties'])
        self.assertEqual(result['properties']['84']['status'], 'timeout')
        self.assertEqual(result['properties']['BE']['status'], 'ok')
        self.assertEqual(client.get.call_args_list[0].args[2], 0x9F)

    def test_empty_and_invalid_maps_fall_back_to_include(self):
        for raw in (b'', b'\x00', b'\x03\x80'):
            client = Mock()
            client.get.side_effect = [[('127.0.0.1', 0x72, raw)],
                                      [('127.0.0.1', 0x72, b'\x15')]]
            result = ex.collect_device(client, '127.0.0.1', b'\x01\x30\x01', {0xBB})
            self.assertFalse(result['map_available'])
            self.assertEqual(set(result['properties']), {'BB'})

    def test_metrics_omit_reserved_values_and_unknown_encodings(self):
        device = {'address': '127.0.0.1', 'eoj': '013001', 'timestamp': 123,
                  'map_available': False, 'properties': {
                      '84': {'status': 'ok', 'value': 'fffe'},
                      'BE': {'status': 'ok', 'value': '7e'},
                      'BB': {'status': 'ok', 'value': 'fb'},
                      'F6': {'status': 'ok', 'value': 'abcd'},
                      'B3': {'status': 'timeout', 'value': ''}}}
        rendered = ex.render_metrics([device], 123, True)
        self.assertIn('echonet_room_temperature_celsius{device="127.0.0.1",eoj="013001"} -5', rendered)
        self.assertNotIn('echonet_power_watts', rendered)
        self.assertNotIn('echonet_outdoor_temperature_celsius', rendered)
        self.assertNotIn('abcd', rendered)
        self.assertIn('epc="0xF6"} 1', rendered)
        self.assertIn('epc="0xB3"} 0', rendered)
        self.assertIn('echonet_devices 1', rendered)


class ProtocolTests(unittest.TestCase):
    def test_parser_rejects_truncated_duplicate_and_trailing_data(self):
        frame = bytes.fromhex('1081000101300105ff017201bb0115')
        self.assertEqual(ex.parse_frame(frame)[4], {0xBB: b'\x15'})
        for value in (frame[:-1], frame + b'\x00', frame[:11],
                      frame[:11] + b'\x02' + frame[12:] + frame[12:]):
            with self.subTest(value=value), self.assertRaises(ValueError):
                ex.parse_frame(value)

    def test_udp_ignores_unrelated_packets_and_sends_only_get(self):
        sock = Mock()
        with patch.object(ex.socket, 'socket', return_value=sock):
            client = ex.Client(timeout=0.05, delay=0)
        wrong = bytes.fromhex('1081000201300105ff017201bb0115')
        right = bytes.fromhex('1081000101300105ff017201bb0115')
        sock.recvfrom.side_effect = [(b'invalid', ('127.0.0.1', 3610)),
                                    (wrong, ('127.0.0.1', 3610)),
                                    (right, ('127.0.0.2', 3610)),
                                    (right, ('127.0.0.1', 3610))]
        self.assertEqual(client.get('127.0.0.1', bytes.fromhex('013001'), 0xBB),
                         [('127.0.0.1', 0x72, b'\x15')])
        self.assertEqual(sock.sendto.call_args.args[0],
                         bytes.fromhex('1081000105ff010130016201bb00'))

    def test_discovery_filters_non_air_conditioners_and_deduplicates(self):
        client = object.__new__(ex.Client)
        row = ('127.0.0.1', 0x72, bytes.fromhex('02013001029001'))
        client.get = Mock(return_value=[row, row, ('127.0.0.2', 0x72, b'\x01')])
        self.assertEqual(client.discover(), {('127.0.0.1', bytes.fromhex('013001'))})

    def test_failed_cycle_drops_old_measurements(self):
        client = Mock()
        client.discover.side_effect = OSError('simulated')
        worker = ex.Exporter(client, [], None, set(), 60, 300)
        worker.snapshot = [{'stale': True}]
        worker.stop.wait = lambda _: worker.stop.set()
        worker.run()
        self.assertEqual(worker.snapshot, [])
        self.assertFalse(worker.cycle_ok)


if __name__ == '__main__':
    unittest.main()
