package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func fromHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}
func TestPropertyMaps(t *testing.T) {
	got, err := decodePropertyMap(fromHex("0380b3bb"))
	if err != nil || !reflect.DeepEqual(got, []byte{0x80, 0xB3, 0xBB}) {
		t.Fatal(got, err)
	}
	raw := make([]byte, 17)
	raw[0] = 64
	for epc := 0x80; epc < 0x100; epc += 2 {
		raw[1+(epc&15)] |= 1 << ((epc >> 4) - 8)
	}
	got, err = decodePropertyMap(raw)
	if err != nil || len(got) != 64 {
		t.Fatal(got, err)
	}
	for _, epc := range got {
		if epc%2 != 0 {
			t.Fatal(epc)
		}
	}
	for _, s := range []string{"", "00", "028080", "0180ff", "017f", "10ff"} {
		if _, err := decodePropertyMap(fromHex(s)); err == nil {
			t.Errorf("accepted bad map %q", s)
		}
	}
}
func TestSelection(t *testing.T) {
	cases := []struct {
		name      string
		selection propertySelection
		detected  []byte
		want      []byte
	}{
		{name: "map only", selection: propertySelection{AutoDetect: true, Fallback: defaultFallbackProperties}, detected: []byte{0x80, 0xBB}, want: []byte{0x80, 0xBB}},
		{name: "map excludes", selection: propertySelection{AutoDetect: true, Fallback: defaultFallbackProperties, Exclude: []byte{0x80}}, detected: []byte{0x80, 0xBB}, want: []byte{0xBB}},
		{name: "fallback only on failure", selection: propertySelection{AutoDetect: true, Fallback: defaultFallbackProperties}, want: defaultFallbackProperties},
		{name: "explicit ignores map", selection: propertySelection{Explicit: []byte{0xBB, 0xBE}, Exclude: []byte{0xBE}}, detected: []byte{0xF6}, want: []byte{0xBB}},
		{name: "fallback disabled", selection: propertySelection{AutoDetect: true}, want: []byte{}},
		{name: "exclude from fallback", selection: propertySelection{AutoDetect: true, Fallback: []byte{0xBB}, Exclude: []byte{0xBB}}, want: []byte{}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.selection.Resolve(tt.detected)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %x want %x", got, tt.want)
			}
		})
	}
}
func TestConfig(t *testing.T) {
	cfg, err := parseConfig(nil, io.Discard)
	if err != nil || !cfg.Collection.Properties.AutoDetect || !reflect.DeepEqual(cfg.Collection.Properties.Fallback, defaultFallbackProperties) || cfg.Timeout != 20*time.Second {
		t.Fatal(cfg, err)
	}
	cfg, err = parseConfig([]string{"--properties=0xBB,be,BB", "--exclude=0xbe", "--timeout=500ms", "--target=192.0.2.1", "--target=192.0.2.1"}, io.Discard)
	if err != nil || cfg.Collection.Properties.AutoDetect || len(cfg.Targets) != 1 || cfg.Timeout != 500*time.Millisecond || !reflect.DeepEqual(cfg.Collection.Properties.Explicit, []byte{0xBB, 0xBE}) {
		t.Fatal(cfg, err)
	}
	cfg, err = parseConfig([]string{"--fallback-properties="}, io.Discard)
	if err != nil || len(cfg.Collection.Properties.Fallback) != 0 {
		t.Fatal(cfg, err)
	}
	cfg, err = parseConfig([]string{"--fallback-properties=0x80", "--exclude=0xBB", "--properties=0xBE", "--properties=auto"}, io.Discard)
	if err != nil || !cfg.Collection.Properties.AutoDetect || len(cfg.Collection.Properties.Explicit) != 0 || !reflect.DeepEqual(cfg.Collection.Properties.Fallback, []byte{0x80}) || !reflect.DeepEqual(cfg.Collection.Properties.Exclude, []byte{0xBB}) {
		t.Fatal(cfg, err)
	}
	for _, args := range [][]string{{"--properties="}, {"--properties=garbage"}, {"--properties=0x79"}, {"--properties=0x100"}, {"--properties=80,"}, {"--fallback-properties=garbage"}, {"--timeout=0s"}, {"--interval=-1s"}, {"--port=65536"}, {"--detect=false"}, {"--include=0x80"}, {"--target=192.0.2.1/000001"}, {"--target=::1"}} {
		if _, err := parseConfig(args, io.Discard); err == nil {
			t.Errorf("accepted bad options %v", args)
		}
	}
}
func TestFrames(t *testing.T) {
	raw := fromHex("1081000101300105ff017201bb0115")
	f, err := parseFrame(raw)
	if err != nil || !bytes.Equal(f.Properties[0xBB], []byte{21}) {
		t.Fatal(f, err)
	}
	duplicate := append(bytes.Clone(raw), raw[12:]...)
	duplicate[11] = 2
	for _, bad := range [][]byte{raw[:len(raw)-1], append(bytes.Clone(raw), 0), raw[:11], duplicate} {
		if _, err := parseFrame(bad); err == nil {
			t.Errorf("accepted malformed frame %x", bad)
		}
	}
	if got := (getRequest{TransactionID: 1, SourceObject: controllerObject, DestinationObject: objectCode{ClassGroup: 1, Class: 0x30, Instance: 1}, PropertyCode: propertyRoomTemperature}).Bytes(); !bytes.Equal(got, fromHex("1081000105ff010130016201bb00")) {
		t.Fatal(hex.EncodeToString(got))
	}
}

type fakePropertyReader struct {
	calls  []byte
	answer func(byte) ([]propertyResponse, error)
}

func (f *fakePropertyReader) ReadProperty(_ context.Context, _ deviceEndpoint, propertyCode byte) (propertyResponse, error) {
	f.calls = append(f.calls, propertyCode)
	responses, err := f.answer(propertyCode)
	if err != nil {
		return propertyResponse{}, err
	}
	if len(responses) == 0 {
		return propertyResponse{}, errResponseTimeout
	}
	return responses[0], nil
}
func TestCollectionFallback(t *testing.T) {
	d := deviceEndpoint{IPAddress: "192.0.2.1", Object: objectCode{ClassGroup: 1, Class: 0x30, Instance: 1}}
	for _, bad := range [][]byte{nil, {0}, {3, 0x80}} {
		f := &fakePropertyReader{answer: func(epc byte) ([]propertyResponse, error) {
			if epc == 0x9F {
				return []propertyResponse{{ServiceCode: 0x72, Data: bad}}, nil
			}
			if epc == propertyRoomTemperature {
				return nil, nil
			}
			return []propertyResponse{{ServiceCode: 0x72, Data: []byte{0x31}}}, nil
		}}
		result := collectDevice(context.Background(), f, d, collectionOptions{Properties: propertySelection{AutoDetect: true, Fallback: defaultFallbackProperties, Exclude: []byte{propertyOperationMode}}, IdentitySources: defaultIdentitySources})
		if result.MapAvailable || len(result.Properties) != 6 || result.Properties["BB"].Status != "timeout" || result.Properties["B3"].Status != "ok" {
			t.Fatal(result)
		}
		if _, ok := result.Properties["FF"]; ok {
			t.Fatal("unexpected brute force scan")
		}
		if _, ok := result.Properties["B0"]; ok {
			t.Fatal("exclude not applied")
		}
	}
}
func TestExplicitPropertiesSkipPropertyMap(t *testing.T) {
	f := &fakePropertyReader{answer: func(epc byte) ([]propertyResponse, error) {
		return []propertyResponse{{ServiceCode: 0x72, Data: []byte{21}}}, nil
	}}
	result := collectDevice(context.Background(), f, deviceEndpoint{}, collectionOptions{Properties: propertySelection{Explicit: []byte{0xBB, 0xBE}, Exclude: []byte{0xBE}}, IdentitySources: defaultIdentitySources})
	if !reflect.DeepEqual(f.calls, []byte{propertyIdentifier, propertySerialNumber, propertyRoomTemperature}) || len(result.Properties) != 1 {
		t.Fatal(f.calls, result)
	}
}
func TestDetectedPropertiesDoNotAddFallbackProperties(t *testing.T) {
	f := &fakePropertyReader{answer: func(epc byte) ([]propertyResponse, error) {
		switch epc {
		case 0x9F:
			return []propertyResponse{{ServiceCode: 0x72, Data: fromHex("038084f6")}}, nil
		case 0x84:
			return nil, errors.New("simulated socket error")
		case 0xF6:
			return []propertyResponse{{ServiceCode: 0x52}}, nil
		default:
			return []propertyResponse{{ServiceCode: 0x72, Data: []byte{21}}}, nil
		}
	}}
	result := collectDevice(context.Background(), f, deviceEndpoint{}, collectionOptions{Properties: propertySelection{AutoDetect: true, Fallback: []byte{0xBB}}, IdentitySources: defaultIdentitySources})
	if !result.MapAvailable || len(result.Properties) != 3 || result.Properties["84"].Status != "error" || result.Properties["F6"].Status != "unavailable" || result.Properties["80"].Status != "ok" {
		t.Fatal(result)
	}
}
func TestMetricsAndHTTP(t *testing.T) {
	s := &state{}
	s.replace([]deviceCollection{{Identity: deviceIdentity{ID: "192.0.2.1"}, IPAddress: "192.0.2.1", ObjectCode: "013001", Timestamp: 123, Properties: map[string]propertyReading{
		"BB": {Status: "ok", Value: "fb"}, "BE": {Status: "ok", Value: "7e"}, "84": {Status: "ok", Value: "fffe"}, "F6": {Status: "ok", Value: "abcd"}, "B3": {Status: "timeout"},
	}}}, nil)
	h := s.handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{"echonet_devices 1", "echonet_room_temperature_celsius{device=\"192.0.2.1\",eoj=\"013001\"} -5", "epc=\"0xF6\"} 1", "epc=\"0xB3\"} 0"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, bad := range []string{"echonet_power_watts", "echonet_outdoor_temperature_celsius", "abcd"} {
		if strings.Contains(body, bad) {
			t.Errorf("unexpected %s", bad)
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/properties", nil))
	var rows []deviceCollection
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Fatal(rec.Body.String(), err)
	}
	s.replace(nil, errors.New("simulated collection failure"))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if strings.Contains(rec.Body.String(), "room_temperature") {
		t.Fatal("stale measurement retained")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/properties", nil))
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatal(rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatal(rec.Code)
	}
}
func TestUDPRequestsAndResponseFiltering(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 3610})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	// The specification fixes the destination port, not the response source port.
	replies, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer replies.Close()
	c, err := newClient(clientOptions{BindAddress: "127.0.0.1", ResponseTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.conn.Close()
	done := make(chan error, 1)
	go func() {
		server.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 64)
		n, peer, err := server.ReadFromUDP(buf)
		if err != nil {
			done <- err
			return
		}
		if !bytes.Equal(buf[:n], fromHex("1081000105ff010130016201bb00")) {
			done <- errors.New("unexpected request")
			return
		}
		for _, raw := range [][]byte{[]byte("invalid"), fromHex("1081000201300105ff017201bb0115"), fromHex("1081000101300105ff017201bb0115")} {
			if _, err := replies.WriteToUDP(raw, peer); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	response, err := c.ReadProperty(context.Background(), deviceEndpoint{IPAddress: "127.0.0.1", Object: objectCode{ClassGroup: 1, Class: 0x30, Instance: 1}}, propertyRoomTemperature)
	if err != nil || !bytes.Equal(response.Data, []byte{21}) {
		t.Fatal(response, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_, err = c.ReadProperty(context.Background(), deviceEndpoint{
		IPAddress: "127.0.0.1",
		Object:    objectCode{ClassGroup: 1, Class: 0x30, Instance: 1},
	}, propertyRoomTemperature)
	if !errors.Is(err, errResponseTimeout) {
		t.Fatalf("expected named timeout error, got %v", err)
	}
}
func TestWaitCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(wait(ctx, time.Hour), context.Canceled) {
		t.Fatal("cancellation ignored")
	}
}

func TestIdentitySourcePriority(t *testing.T) {
	identifier := fromHex("fe0000010102030405060708090a0b0c0d")
	successfulIdentifier := func(code byte) ([]propertyResponse, error) {
		return []propertyResponse{{ServiceCode: serviceGetResponse, Data: identifier}}, nil
	}
	reader := &fakePropertyReader{answer: successfulIdentifier}
	endpoint := deviceEndpoint{IPAddress: "192.0.2.10"}
	identity := resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: endpoint}, defaultIdentitySources)
	if identity.ID != hex.EncodeToString(identifier) || !reflect.DeepEqual(reader.calls, []byte{propertyIdentifier}) {
		t.Fatal(identity, reader.calls)
	}
	reader.calls = nil
	identity = resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: endpoint}, []identitySource{identityIPAddress, identityIdentificationNumber})
	if identity.ID != endpoint.IPAddress || len(reader.calls) != 0 {
		t.Fatal(identity, reader.calls)
	}
}

func TestIdentitySurvivesIPAddressChanges(t *testing.T) {
	reader := &fakePropertyReader{answer: func(code byte) ([]propertyResponse, error) {
		return []propertyResponse{{ServiceCode: serviceGetResponse, Data: fromHex("fe0000010102030405060708090a0b0c0d")}}, nil
	}}
	first := resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: deviceEndpoint{IPAddress: "192.0.2.10"}}, defaultIdentitySources)
	second := resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: deviceEndpoint{IPAddress: "192.0.2.11"}}, defaultIdentitySources)
	if first != second || first.ID != "fe0000010102030405060708090a0b0c0d" {
		t.Fatal(first, second)
	}
	before := renderMetrics([]deviceCollection{{Identity: first, IPAddress: "192.0.2.10", ObjectCode: "013001", Properties: map[string]propertyReading{"BB": {Status: "ok", Value: "15"}}}}, 123, true)
	after := renderMetrics([]deviceCollection{{Identity: second, IPAddress: "192.0.2.11", ObjectCode: "013001", Properties: map[string]propertyReading{"BB": {Status: "ok", Value: "15"}}}}, 123, true)
	metricLine := func(body string) string {
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "echonet_room_temperature_celsius{") {
				return line
			}
		}
		return ""
	}
	if metricLine(before) == "" || metricLine(before) != metricLine(after) {
		t.Fatal("measurement identity changed with IP")
	}
	if !strings.Contains(after, `address="192.0.2.11"`) || strings.Contains(metricLine(after), "192.0.2.") {
		t.Fatal(after)
	}
}

func TestSerialNumberFallback(t *testing.T) {
	reader := &fakePropertyReader{answer: func(code byte) ([]propertyResponse, error) {
		var data []byte
		switch code {
		case propertyIdentifier:
			return nil, errResponseTimeout
		case propertySerialNumber:
			data = append([]byte("SERIAL123"), 0, 0, 0)
		case propertyManufacturerCode:
			data = []byte{0, 0, 1}
		case propertyProductCode:
			data = append([]byte("MODEL123"), 0, 0, 0, 0)
		}
		return []propertyResponse{{ServiceCode: serviceGetResponse, Data: data}}, nil
	}}
	identity := resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader}, defaultIdentitySources)
	if !strings.HasPrefix(identity.ID, "serial:000001:") {
		t.Fatal(identity)
	}
	if !reflect.DeepEqual(reader.calls, []byte{propertyIdentifier, propertySerialNumber, propertyManufacturerCode, propertyProductCode}) {
		t.Fatal(reader.calls)
	}
}

func TestIdentityFallbackMustBeConfigured(t *testing.T) {
	for _, raw := range [][]byte{nil, {0}, fromHex("ff0000010102030405060708090a0b0c0d"), fromHex("fe000001")} {
		reader := &fakePropertyReader{answer: func(code byte) ([]propertyResponse, error) {
			return []propertyResponse{{ServiceCode: serviceGetResponse, Data: raw}}, nil
		}}
		endpoint := deviceEndpoint{IPAddress: "192.0.2.10"}
		identity := resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: endpoint}, defaultIdentitySources)
		if identity.ID != endpoint.IPAddress {
			t.Fatal(identity)
		}
		identity = resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: endpoint}, []identitySource{identityIdentificationNumber})
		if identity.ID != "" {
			t.Fatal(identity)
		}
	}
	body := renderMetrics([]deviceCollection{{IPAddress: "192.0.2.10", ObjectCode: "013001", Identity: deviceIdentity{}, Properties: map[string]propertyReading{"BB": {Status: "ok", Value: "15"}}}}, 123, true)
	if strings.Contains(body, "echonet_room_temperature_celsius{") || !strings.Contains(body, `echonet_device_identity_available{address="192.0.2.10",eoj="013001"} 0`) {
		t.Fatal(body)
	}
}

func TestIdentitySourceOptions(t *testing.T) {
	cfg, err := parseConfig([]string{"--identity-sources=serial_number,ip_address"}, io.Discard)
	if err != nil || !reflect.DeepEqual(cfg.Collection.IdentitySources, []identitySource{identitySerialNumber, identityIPAddress}) {
		t.Fatal(cfg, err)
	}
	for _, value := range []string{"", "unknown", "identification_number,"} {
		if _, err := parseConfig([]string{"--identity-sources=" + value}, io.Discard); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
}

func TestIdentityPropertiesAreReadOnce(t *testing.T) {
	reader := &fakePropertyReader{answer: func(code byte) ([]propertyResponse, error) {
		return []propertyResponse{{ServiceCode: serviceGetResponse, Data: fromHex("fe0000010102030405060708090a0b0c0d")}}, nil
	}}
	result := collectDevice(context.Background(), reader, deviceEndpoint{}, collectionOptions{
		Properties: propertySelection{Explicit: []byte{propertyIdentifier}}, IdentitySources: defaultIdentitySources,
	})
	if !reflect.DeepEqual(reader.calls, []byte{propertyIdentifier}) || result.Identity.ID != "fe0000010102030405060708090a0b0c0d" || result.Properties["83"].Status != "ok" {
		t.Fatal(reader.calls, result)
	}
}

func TestAutoModeCollectsOnlyAdvertisedProperties(t *testing.T) {
	source := &fakePropertyReader{answer: func(code byte) ([]propertyResponse, error) {
		if code == propertyGetMap {
			return []propertyResponse{{ServiceCode: serviceGetResponse, Data: []byte{2, propertyRoomTemperature, propertyOutdoorTemperature}}}, nil
		}
		return []propertyResponse{{ServiceCode: serviceGetResponse, Data: []byte{21}}}, nil
	}}
	result := collectDevice(context.Background(), source, deviceEndpoint{IPAddress: "192.0.2.1"}, collectionOptions{
		Properties:      propertySelection{AutoDetect: true, Fallback: defaultFallbackProperties},
		IdentitySources: []identitySource{identityIPAddress},
	})
	if len(result.Properties) != 2 || !reflect.DeepEqual(source.calls, []byte{propertyGetMap, propertyRoomTemperature, propertyOutdoorTemperature}) {
		t.Fatal("fallback properties were added despite an available map", source.calls)
	}
}

func TestFallbackDefaultsFollowRequiredMonitoringProperties(t *testing.T) {
	cfg, err := parseConfig(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	expected := []byte{0x80, 0x88, 0x8F, 0xA0, 0xB0, 0xB3, 0xBB}
	if !reflect.DeepEqual(cfg.Collection.Properties.Fallback, expected) {
		t.Fatal(cfg.Collection.Properties.Fallback)
	}
	for _, test := range []struct {
		code, raw string
		name      string
		value     float64
	}{
		{code: "8F", raw: "41", name: "power_saving", value: 1},
		{code: "8F", raw: "42", name: "power_saving", value: 0},
		{code: "A0", raw: "31", name: "fan_speed_setting", value: 49},
		{code: "A0", raw: "41", name: "fan_speed_setting", value: 65},
	} {
		got, ok := decodeMeasurement(test.code, fromHex(test.raw))
		if !ok || got.name != test.name || got.value != test.value {
			t.Fatal(got, ok)
		}
	}
	for _, test := range []struct{ code, raw string }{{"8F", "00"}, {"A0", "42"}, {"A0", ""}} {
		if _, ok := decodeMeasurement(test.code, fromHex(test.raw)); ok {
			t.Fatal("invalid fallback reading was exported", test)
		}
	}
}

func TestAirConditionerInstanceRange(t *testing.T) {
	for _, instance := range []byte{0, 1, 0x7F, 0x80, 0xFF} {
		object := objectCode{ClassGroup: 1, Class: 0x30, Instance: instance}
		want := instance >= 1 && instance <= 0x7F
		if object.IsAirConditioner() != want {
			t.Fatalf("instance %02X: wanted valid=%v", instance, want)
		}
		_, err := parseTarget(fmt.Sprintf("192.0.2.10/0130%02X", instance))
		if (err == nil) != want {
			t.Fatalf("target instance %02X: %v", instance, err)
		}
	}
}

func TestDeviceMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, location, product, status, wantLocation, wantProduct string
	}{
		{"living room", "08", "41432d313233000000000000", "ok", "08", "AC-123"},
		{"free definition", "80", "41432d3435362020", "ok", "80", "AC-456"},
		{"missing", "", "", "", "", ""},
		{"failed read", "08", "4143", "timeout", "", ""},
		{"bad hex", "zz", "zz", "ok", "", ""},
		{"invalid length", "0800", "41414141414141414141414141", "ok", "", ""},
		{"non printable", "00", "41430042", "ok", "00", ""},
		{"non ASCII", "ff", "ff", "ok", "ff", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			properties := map[string]propertyReading{
				"81": {Status: tc.status, Value: tc.location},
				"8C": {Status: tc.status, Value: tc.product},
			}
			location, product := deviceMetadata(properties)
			if location != tc.wantLocation || product != tc.wantProduct {
				t.Fatalf("metadata = %q, %q; want %q, %q", location, product, tc.wantLocation, tc.wantProduct)
			}
			body := renderMetrics([]deviceCollection{{Identity: deviceIdentity{ID: "ac1"}, ObjectCode: "013001", Properties: properties}}, 123, true)
			if !strings.Contains(body, "installation_location=\""+tc.wantLocation+"\",product_code=\""+tc.wantProduct+"\"}") {
				t.Fatalf("missing metadata labels: %s", body)
			}
		})
	}
}
