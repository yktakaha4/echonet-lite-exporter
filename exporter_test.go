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
	got, err := decodeMap(fromHex("0380b3bb"))
	if err != nil || !reflect.DeepEqual(got, []byte{0x80, 0xB3, 0xBB}) {
		t.Fatal(got, err)
	}
	raw := make([]byte, 17)
	raw[0] = 64
	for epc := 0x80; epc < 0x100; epc += 2 {
		raw[1+(epc&15)] |= 1 << ((epc >> 4) - 8)
	}
	got, err = decodeMap(raw)
	if err != nil || len(got) != 64 {
		t.Fatal(got, err)
	}
	for _, epc := range got {
		if epc%2 != 0 {
			t.Fatal(epc)
		}
	}
	for _, s := range []string{"", "00", "028080", "0180ff", "017f", "10ff"} {
		if _, err := decodeMap(fromHex(s)); err == nil {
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
		got := selectProperties(tt.mapped, tt.include, tt.exclude, tt.detect)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("got %x want %x", got, tt.want)
		}
	}
}
func TestConfig(t *testing.T) {
	c, err := parseConfig(nil, io.Discard)
	if err != nil || !c.Detect || !reflect.DeepEqual(c.Include, defaultInclude) {
		t.Fatal(c, err)
	}
	c, err = parseConfig([]string{"--detect=false", "--include", "0xBB,be,BB", "--exclude", "0xbe", "--timeout", "500ms", "--target", "192.0.2.1", "--target", "192.0.2.1"}, io.Discard)
	if err != nil || c.Detect || len(c.Targets) != 1 || c.Timeout != 500*time.Millisecond || !reflect.DeepEqual(c.Include, []byte{0xBB, 0xBE}) {
		t.Fatal(c, err)
	}
	c, err = parseConfig([]string{"--include", ""}, io.Discard)
	if err != nil || len(c.Include) != 0 {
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
	if got := getFrame(1, [3]byte{1, 0x30, 1}, 0xBB); !bytes.Equal(got, fromHex("1081000105ff010130016201bb00")) {
		t.Fatal(hex.EncodeToString(got))
	}
}

type fakeGetter struct {
	calls  []byte
	answer func(byte) ([]reply, error)
}

func (f *fakeGetter) Get(_ context.Context, _ device, epc byte, _ bool) ([]reply, error) {
	f.calls = append(f.calls, epc)
	return f.answer(epc)
}
func TestCollectionFallback(t *testing.T) {
	d := device{Address: "192.0.2.1", EOJ: [3]byte{1, 0x30, 1}}
	for _, bad := range [][]byte{nil, {0}, {3, 0x80}} {
		f := &fakeGetter{answer: func(epc byte) ([]reply, error) {
			if epc == 0x9F {
				return []reply{{ESV: 0x72, Value: bad}}, nil
			}
			if epc == 0x84 {
				return nil, nil
			}
			return []reply{{ESV: 0x72, Value: []byte{0x31}}}, nil
		}}
		result := collectDevice(context.Background(), f, d, defaultInclude, []byte{0x85}, true)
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
	f := &fakeGetter{answer: func(epc byte) ([]reply, error) { return []reply{{ESV: 0x72, Value: []byte{21}}}, nil }}
	result := collectDevice(context.Background(), f, device{}, []byte{0xBB, 0xBE}, []byte{0xBE}, false)
	if !reflect.DeepEqual(f.calls, []byte{0xBB}) || len(result.Properties) != 1 {
		t.Fatal(f.calls, result)
	}
}
func TestDetectedUnionAndPropertyFailures(t *testing.T) {
	f := &fakeGetter{answer: func(epc byte) ([]reply, error) {
		switch epc {
		case 0x9F:
			return []reply{{ESV: 0x72, Value: fromHex("038084f6")}}, nil
		case 0x84:
			return nil, errors.New("simulated socket error")
		case 0xF6:
			return []reply{{ESV: 0x52}}, nil
		default:
			return []reply{{ESV: 0x72, Value: []byte{21}}}, nil
		}
	}}
	result := collectDevice(context.Background(), f, device{}, []byte{0xBB}, nil, true)
	if !result.MapAvailable || len(result.Properties) != 4 || result.Properties["84"].Status != "error" || result.Properties["F6"].Status != "unavailable" || result.Properties["BB"].Status != "ok" {
		t.Fatal(result)
	}
}
func TestMetricsAndHTTP(t *testing.T) {
	s := &state{}
	s.replace([]collection{{Address: "192.0.2.1", EOJ: "013001", Timestamp: 123, Properties: map[string]property{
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
	var rows []collection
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
	c, err := newClient("127.0.0.1", "", 0, false, 100*time.Millisecond, 0)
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
	replies, err := c.Get(context.Background(), device{Address: "127.0.0.1", EOJ: [3]byte{1, 0x30, 1}}, 0xBB, false)
	if err != nil || len(replies) != 1 || !bytes.Equal(replies[0].Value, []byte{21}) {
		t.Fatal(replies, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
func TestWaitCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(wait(ctx, time.Hour), context.Canceled) {
		t.Fatal("cancellation ignored")
	}
}
