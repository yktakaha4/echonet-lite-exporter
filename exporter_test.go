package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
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
		mapped, include, exclude []byte
		detect                   bool
		want                     []byte
	}{
		{[]byte{0x80}, []byte{0xBB, 0xBE}, []byte{0xBE}, true, []byte{0x80, 0xBB}},
		{[]byte{0xF6}, defaultInclude, nil, true, append(append([]byte{}, defaultInclude...), 0xF6)},
		{nil, defaultInclude, nil, true, defaultInclude},
		{[]byte{0xF6}, []byte{0xBB}, nil, false, []byte{0xBB}},
		{nil, []byte{0xBB}, []byte{0xBB}, true, []byte{}},
	}
	for _, tt := range cases {
		got := (propertySelection{Detect: tt.detect, Include: tt.include, Exclude: tt.exclude}).Resolve(tt.mapped)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("got %x want %x", got, tt.want)
		}
	}
}
func TestConfig(t *testing.T) {
	c, err := parseConfig(nil, io.Discard)
	if err != nil || !c.Collection.Properties.Detect || !reflect.DeepEqual(c.Collection.Properties.Include, defaultInclude) {
		t.Fatal(c, err)
	}
	c, err = parseConfig([]string{"--detect=false", "--include", "0xBB,be,BB", "--exclude", "0xbe", "--timeout", "500ms", "--target", "192.0.2.1", "--target", "192.0.2.1"}, io.Discard)
	if err != nil || c.Collection.Properties.Detect || len(c.Targets) != 1 || c.Timeout != 500*time.Millisecond || !reflect.DeepEqual(c.Collection.Properties.Include, []byte{0xBB, 0xBE}) {
		t.Fatal(c, err)
	}
	c, err = parseConfig([]string{"--include", ""}, io.Discard)
	if err != nil || len(c.Collection.Properties.Include) != 0 {
		t.Fatal(c, err)
	}
	for _, args := range [][]string{{"--include", "garbage"}, {"--include", "0x79"}, {"--include", "0x100"}, {"--include", "80,"}, {"--timeout", "0s"}, {"--interval", "-1s"}, {"--port", "65536"}, {"--detect", "false"}, {"--target", "192.0.2.1/000001"}, {"--target", "::1"}} {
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
			if epc == 0x84 {
				return nil, nil
			}
			return []propertyResponse{{ServiceCode: 0x72, Data: []byte{0x31}}}, nil
		}}
		result := collectDevice(context.Background(), f, d, collectionOptions{Properties: propertySelection{Detect: true, Include: defaultInclude, Exclude: []byte{0x85}}, IdentitySources: defaultIdentitySources})
		if result.MapAvailable || len(result.Properties) != 8 || result.Properties["84"].Status != "timeout" || result.Properties["BE"].Status != "ok" {
			t.Fatal(result)
		}
		if _, ok := result.Properties["FF"]; ok {
			t.Fatal("unexpected brute force scan")
		}
		if _, ok := result.Properties["85"]; ok {
			t.Fatal("exclude not applied")
		}
	}
}
func TestDetectionDisabled(t *testing.T) {
	f := &fakePropertyReader{answer: func(epc byte) ([]propertyResponse, error) {
		return []propertyResponse{{ServiceCode: 0x72, Data: []byte{21}}}, nil
	}}
	result := collectDevice(context.Background(), f, deviceEndpoint{}, collectionOptions{Properties: propertySelection{Include: []byte{0xBB, 0xBE}, Exclude: []byte{0xBE}}, IdentitySources: defaultIdentitySources})
	if !reflect.DeepEqual(f.calls, []byte{propertyIdentifier, propertySerialNumber, propertyRoomTemperature}) || len(result.Properties) != 1 {
		t.Fatal(f.calls, result)
	}
}
func TestDetectedUnionAndPropertyFailures(t *testing.T) {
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
	result := collectDevice(context.Background(), f, deviceEndpoint{}, collectionOptions{Properties: propertySelection{Detect: true, Include: []byte{0xBB}}, IdentitySources: defaultIdentitySources})
	if !result.MapAvailable || len(result.Properties) != 4 || result.Properties["84"].Status != "error" || result.Properties["F6"].Status != "unavailable" || result.Properties["BB"].Status != "ok" {
		t.Fatal(result)
	}
}
func TestMetricsAndHTTP(t *testing.T) {
	s := &state{}
	s.replace([]deviceCollection{{Identity: deviceIdentity{ID: "192.0.2.1", Source: "ip_address"}, IPAddress: "192.0.2.1", ObjectCode: "013001", Timestamp: 123, Properties: map[string]propertyReading{
		"BB": {Status: "ok", Value: "fb"}, "BE": {Status: "ok", Value: "7e"}, "84": {Status: "ok", Value: "fffe"}, "F6": {Status: "ok", Value: "abcd"}, "B3": {Status: "timeout"},
	}}}, true)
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
	s.replace(nil, false)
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
			if _, err := server.WriteToUDP(raw, peer); err != nil {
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
	if identity.Source != "identification_number" || !reflect.DeepEqual(reader.calls, []byte{propertyIdentifier}) {
		t.Fatal(identity, reader.calls)
	}
	reader.calls = nil
	identity = resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: endpoint}, []identitySource{identityIPAddress, identityIdentificationNumber})
	if identity.Source != "ip_address" || len(reader.calls) != 0 {
		t.Fatal(identity, reader.calls)
	}
}

func TestIdentitySurvivesIPAddressChanges(t *testing.T) {
	reader := &fakePropertyReader{answer: func(code byte) ([]propertyResponse, error) {
		return []propertyResponse{{ServiceCode: serviceGetResponse, Data: fromHex("fe0000010102030405060708090a0b0c0d")}}, nil
	}}
	first := resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: deviceEndpoint{IPAddress: "192.0.2.10"}}, defaultIdentitySources)
	second := resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: deviceEndpoint{IPAddress: "192.0.2.11"}}, defaultIdentitySources)
	if first != second || first.Source != "identification_number" {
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
	if identity.Source != "serial_number" || !strings.HasPrefix(identity.ID, "serial:000001:") {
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
		if identity.ID != endpoint.IPAddress || identity.Source != "ip_address" {
			t.Fatal(identity)
		}
		identity = resolveDeviceIdentity(context.Background(), &devicePropertyReader{source: reader, endpoint: endpoint}, []identitySource{identityIdentificationNumber})
		if identity.ID != "" || identity.Source != "unavailable" {
			t.Fatal(identity)
		}
	}
	body := renderMetrics([]deviceCollection{{IPAddress: "192.0.2.10", ObjectCode: "013001", Identity: deviceIdentity{Source: "unavailable"}, Properties: map[string]propertyReading{"BB": {Status: "ok", Value: "15"}}}}, 123, true)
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
		Properties: propertySelection{Include: []byte{propertyIdentifier}}, IdentitySources: defaultIdentitySources,
	})
	if !reflect.DeepEqual(reader.calls, []byte{propertyIdentifier}) || result.Identity.Source != "identification_number" || result.Properties["83"].Status != "ok" {
		t.Fatal(reader.calls, result)
	}
}
