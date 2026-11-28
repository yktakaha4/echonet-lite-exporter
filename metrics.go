package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type measurement struct {
	name, help string
	value      float64
}

func decodeMeasurement(code string, raw []byte) (measurement, bool) {
	var m measurement
	if len(raw) == 1 {
		b := raw[0]
		switch code {
		case "80":
			if b != 0x30 && b != 0x31 {
				return m, false
			}
			m = measurement{"operation", "Operation state (1 on, 0 off).", float64(0x31 - b)}
		case "88":
			if b != 0x41 && b != 0x42 {
				return m, false
			}
			m = measurement{"fault", "Fault state (1 fault, 0 no fault).", float64(0x42 - b)}
		case "8F":
			if b != 0x41 && b != 0x42 {
				return m, false
			}
			m = measurement{"power_saving", "Power saving setting (1 enabled, 0 disabled).", float64(0x42 - b)}
		case "A0":
			if (b < 0x31 || b > 0x38) && b != 0x41 {
				return m, false
			}
			m = measurement{"fan_speed_setting", "ECHONET Lite fan speed setting code (49..56 manual levels, 65 automatic).", float64(b)}
		case "B0":
			if b < 0x40 || b > 0x45 {
				return m, false
			}
			m = measurement{"operation_mode", "ECHONET Lite operation mode code.", float64(b)}
		case "B3":
			if b > 50 {
				return m, false
			}
			m = measurement{"target_temperature_celsius", "Configured temperature in degrees Celsius.", float64(b)}
		case "BB", "BE":
			if b == 0x7E || b == 0x7F || b == 0x80 {
				return m, false
			}
			if code == "BB" {
				m = measurement{"room_temperature_celsius", "Room temperature in degrees Celsius.", float64(int8(b))}
			} else {
				m = measurement{"outdoor_temperature_celsius", "Outdoor temperature in degrees Celsius.", float64(int8(b))}
			}
		default:
			return m, false
		}
	} else if code == "84" && len(raw) == 2 {
		n := binary.BigEndian.Uint16(raw)
		if n > 0xFFFD {
			return m, false
		}
		m = measurement{"power_watts", "Measured instantaneous power in watts.", float64(n)}
	} else if code == "85" && len(raw) == 4 {
		n := binary.BigEndian.Uint32(raw)
		if n > 999999999 {
			return m, false
		}
		m = measurement{"energy_joules", "Cumulative measured energy in joules.", float64(n) * 3600}
	} else {
		return m, false
	}
	return m, true
}
func escapeLabel(value string) string {
	return strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\"", "\\\"").Replace(value)
}

// Metadata is optional and comes only from successfully collected properties.
func deviceMetadata(properties map[string]propertyReading) (location, product string) {
	if p := properties["81"]; p.Status == "ok" {
		if raw, err := hex.DecodeString(p.Value); err == nil && len(raw) == 1 {
			location = fmt.Sprintf("%02x", raw[0])
		}
	}
	if p := properties["8C"]; p.Status == "ok" {
		if raw, err := hex.DecodeString(p.Value); err == nil && len(raw) <= 12 {
			product = strings.TrimRight(string(raw), "\x00 ")
			for _, b := range []byte(product) {
				if b < 0x20 || b > 0x7e {
					product = ""
					break
				}
			}
		}
	}
	return location, product
}
func boolNumber(value bool) float64 {
	if value {
		return 1
	}
	return 0
}
func renderMetrics(devices []deviceCollection, last float64, success bool) string {
	var out strings.Builder
	emitted := map[string]bool{}
	emit := func(name, help, labels string, value float64) {
		name = "echonet_" + name
		if !emitted[name] {
			fmt.Fprintf(&out, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
			emitted[name] = true
		}
		fmt.Fprintf(&out, "%s%s %s\n", name, labels, strconv.FormatFloat(value, 'g', -1, 64))
	}
	emit("collection_success", "Whether discovery succeeded and every device had an identity and all selected property reads succeeded.", "", boolNumber(success))
	emit("last_collection_timestamp_seconds", "Last completed collection cycle.", "", last)
	emit("devices", "Number of devices in the latest collection.", "", float64(len(devices)))
	for _, d := range devices {
		identity := d.Identity
		addressLabels := fmt.Sprintf("{address=\"%s\",eoj=\"%s\"}", escapeLabel(d.IPAddress), escapeLabel(d.ObjectCode))
		emit("device_identity_available", "Whether a configured identity source succeeded.", addressLabels, boolNumber(identity.ID != ""))
		if identity.ID == "" {
			continue
		}
		labels := fmt.Sprintf("device=\"%s\",eoj=\"%s\"", escapeLabel(identity.ID), escapeLabel(d.ObjectCode))
		location, product := deviceMetadata(d.Properties)
		infoLabels := fmt.Sprintf("{%s,address=\"%s\",installation_location=\"%s\",product_code=\"%s\"}", labels, escapeLabel(d.IPAddress), escapeLabel(location), escapeLabel(product))
		emit("device_info", "Device identity, current network address and optional installation metadata.", infoLabels, 1)
		emit("device_collection_success", "Whether this device had an identity and all selected property reads succeeded.", "{"+labels+"}", boolNumber(d.Successful()))
		emit("property_map_available", "Whether the Get property map was readable.", "{"+labels+"}", boolNumber(d.MapAvailable))
		emit("device_last_collection_timestamp_seconds", "Last collection of this device.", "{"+labels+"}", d.Timestamp)
		codes := make([]string, 0, len(d.Properties))
		for code := range d.Properties {
			codes = append(codes, code)
		}
		sort.Strings(codes)
		for _, code := range codes {
			p := d.Properties[code]
			emit("property_read_success", "Whether a property returned a nonempty Get response.", "{"+labels+",epc=\"0x"+escapeLabel(code)+"\"}", boolNumber(p.Status == "ok"))
			if p.Status != "ok" {
				continue
			}
			raw, err := hex.DecodeString(p.Value)
			if err != nil {
				continue
			}
			if m, ok := decodeMeasurement(code, raw); ok {
				emit(m.name, m.help, "{"+labels+"}", m.value)
			}
		}
	}
	return out.String()
}
