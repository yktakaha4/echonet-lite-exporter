package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

var controller = [3]byte{5, 255, 1}
var node = [3]byte{14, 240, 1}
var multicast = net.IPv4(224, 0, 23, 0)
var defaultInclude = []byte{0x80, 0x84, 0x85, 0x88, 0xA0, 0xB0, 0xB3, 0xBB, 0xBE}

type device struct {
	Address string
	EOJ     [3]byte
}
type reply struct {
	Device device
	ESV    byte
	Value  []byte
}
type frame struct {
	TID            uint16
	Source, Target [3]byte
	ESV            byte
	Properties     map[byte][]byte
}

func parseEPCs(s string) ([]byte, error) {
	var result []byte
	if strings.TrimSpace(s) == "" {
		return result, nil
	}
	seen := map[byte]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(part)), "0x")
		if len(part) != 2 {
			return nil, fmt.Errorf("expected hexadecimal EPCs 0x80..0xFF")
		}
		raw, err := hex.DecodeString(part)
		if err != nil || raw[0] < 0x80 {
			return nil, fmt.Errorf("expected hexadecimal EPCs 0x80..0xFF")
		}
		if !seen[raw[0]] {
			result = append(result, raw[0])
			seen[raw[0]] = true
		}
	}
	return result, nil
}
func decodeMap(raw []byte) ([]byte, error) {
	if len(raw) == 0 || raw[0] == 0 {
		return nil, errors.New("empty property map")
	}
	count := int(raw[0])
	var props []byte
	if count < 16 {
		if len(raw) != count+1 {
			return nil, errors.New("invalid property list length")
		}
		props = append(props, raw[1:]...)
	} else {
		if len(raw) != 17 {
			return nil, errors.New("invalid property bitmap length")
		}
		for col, b := range raw[1:] {
			for bit := 0; bit < 8; bit++ {
				if b&(1<<bit) != 0 {
					props = append(props, byte(0x80+16*bit+col))
				}
			}
		}
	}
	seen := map[byte]bool{}
	for _, epc := range props {
		if epc < 0x80 || seen[epc] {
			return nil, errors.New("invalid property map contents")
		}
		seen[epc] = true
	}
	if len(props) != count {
		return nil, errors.New("property map count mismatch")
	}
	return props, nil
}
func selectProperties(mapped, include, exclude []byte, detect bool) []byte {
	selected := map[byte]bool{}
	if detect {
		for _, epc := range mapped {
			selected[epc] = true
		}
	}
	for _, epc := range include {
		selected[epc] = true
	}
	for _, epc := range exclude {
		delete(selected, epc)
	}
	result := make([]byte, 0, len(selected))
	for epc := range selected {
		result = append(result, epc)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}
func parseFrame(raw []byte) (frame, error) {
	var f frame
	if len(raw) < 12 || raw[0] != 0x10 || raw[1] != 0x81 {
		return f, errors.New("invalid ECHONET header")
	}
	f.TID = binary.BigEndian.Uint16(raw[2:4])
	copy(f.Source[:], raw[4:7])
	copy(f.Target[:], raw[7:10])
	f.ESV = raw[10]
	f.Properties = map[byte][]byte{}
	offset := 12
	for i := 0; i < int(raw[11]); i++ {
		if offset+2 > len(raw) {
			return f, errors.New("truncated property header")
		}
		epc, size := raw[offset], int(raw[offset+1])
		offset += 2
		if _, ok := f.Properties[epc]; ok || offset+size > len(raw) {
			return f, errors.New("invalid property payload")
		}
		f.Properties[epc] = bytes.Clone(raw[offset : offset+size])
		offset += size
	}
	if offset != len(raw) {
		return f, errors.New("trailing frame data")
	}
	return f, nil
}
func getFrame(tid uint16, eoj [3]byte, epc byte) []byte {
	raw := []byte{0x10, 0x81, 0, 0}
	binary.BigEndian.PutUint16(raw[2:], tid)
	raw = append(raw, controller[:]...)
	raw = append(raw, eoj[:]...)
	return append(raw, 0x62, 1, epc, 0)
}
func parseTarget(value string) (device, error) {
	parts := strings.Split(value, "/")
	d := device{Address: parts[0], EOJ: [3]byte{1, 0x30, 1}}
	if ip := net.ParseIP(d.Address); ip == nil || ip.To4() == nil {
		return d, errors.New("target must be IPv4[/013001]")
	}
	d.Address = net.ParseIP(d.Address).To4().String()
	if len(parts) > 2 {
		return d, errors.New("invalid target")
	}
	if len(parts) == 2 {
		raw, err := hex.DecodeString(parts[1])
		if err != nil || len(raw) != 3 {
			return d, errors.New("invalid EOJ")
		}
		copy(d.EOJ[:], raw)
	}
	if d.EOJ[0] != 1 || d.EOJ[1] != 0x30 || d.EOJ[2] == 0 {
		return d, errors.New("target must be a home air conditioner")
	}
	return d, nil
}
func interfaceFor(value string) (*net.Interface, net.IP, error) {
	if value == "" || value == "0.0.0.0" {
		return nil, nil, nil
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, nil, err
	}
	for _, ifi := range interfaces {
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addrs {
			ip, _, err := net.ParseCIDR(address.String())
			if err == nil && ip.To4() != nil && (ifi.Name == value || ip.String() == value) {
				return &ifi, ip.To4(), nil
			}
		}
	}
	return nil, nil, fmt.Errorf("no local IPv4 interface for %q", value)
}

type client struct {
	conn           *net.UDPConn
	timeout, delay time.Duration
	last           time.Time
	tid            uint16
}

func newClient(bind, iface string, port int, discovery bool, timeout, delay time.Duration) (*client, error) {
	if ip := net.ParseIP(bind); ip == nil || ip.To4() == nil {
		return nil, errors.New("bind must be an IPv4 address")
	}
	if iface == "" && bind != "0.0.0.0" {
		iface = bind
	}
	ifi, ip, err := interfaceFor(iface)
	if err != nil {
		return nil, err
	}
	var conn *net.UDPConn
	if discovery {
		conn, err = net.ListenMulticastUDP("udp4", ifi, &net.UDPAddr{IP: multicast, Port: port})
	} else {
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(bind), Port: port})
	}
	if err != nil {
		return nil, err
	}
	if discovery {
		if err = configureMulticast(conn, ip); err != nil {
			conn.Close()
			return nil, err
		}
	}
	return &client{conn: conn, timeout: timeout, delay: delay}, nil
}
func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(max(d, 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func (c *client) Get(ctx context.Context, d device, epc byte, discovery bool) ([]reply, error) {
	if err := wait(ctx, c.delay-time.Since(c.last)); err != nil {
		return nil, err
	}
	c.tid++
	raw := getFrame(c.tid, d.EOJ, epc)
	if _, err := c.conn.WriteToUDP(raw, &net.UDPAddr{IP: net.ParseIP(d.Address), Port: 3610}); err != nil {
		return nil, err
	}
	c.last = time.Now()
	deadline := c.last.Add(c.timeout)
	if stop, ok := ctx.Deadline(); ok && stop.Before(deadline) {
		deadline = stop
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	var results []reply
	buf := make([]byte, 4096)
	for {
		n, peer, err := c.conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return results, nil
			}
			return nil, err
		}
		f, err := parseFrame(buf[:n])
		if err != nil {
			continue
		}
		value, ok := f.Properties[epc]
		if !ok || f.TID != c.tid || f.Target != controller || peer.Port != 3610 || (f.ESV != 0x72 && f.ESV != 0x52) {
			continue
		}
		if discovery {
			if f.Source[0] != node[0] || f.Source[1] != node[1] {
				continue
			}
		} else if peer.IP.String() != d.Address || f.Source != d.EOJ {
			continue
		}
		results = append(results, reply{Device: device{Address: peer.IP.String(), EOJ: f.Source}, ESV: f.ESV, Value: value})
		if !discovery {
			return results, nil
		}
	}
}
func (c *client) Discover(ctx context.Context) ([]device, error) {
	found := map[device]bool{}
	for attempt := 0; attempt < 2; attempt++ {
		replies, err := c.Get(ctx, device{Address: multicast.String(), EOJ: node}, 0xD6, true)
		if err != nil {
			return nil, err
		}
		for _, r := range replies {
			if r.ESV != 0x72 || len(r.Value) == 0 || len(r.Value) != 1+3*int(r.Value[0]) {
				continue
			}
			for offset := 1; offset < len(r.Value); offset += 3 {
				var eoj [3]byte
				copy(eoj[:], r.Value[offset:offset+3])
				if eoj[0] == 1 && eoj[1] == 0x30 && eoj[2] != 0 {
					found[device{r.Device.Address, eoj}] = true
				}
			}
		}
	}
	result := make([]device, 0, len(found))
	for d := range found {
		result = append(result, d)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Address != result[j].Address {
			return result[i].Address < result[j].Address
		}
		return bytes.Compare(result[i].EOJ[:], result[j].EOJ[:]) < 0
	})
	return result, nil
}

type property struct {
	Status string `json:"status"`
	Value  string `json:"value"`
}
type collection struct {
	Address      string              `json:"address"`
	EOJ          string              `json:"eoj"`
	MapAvailable bool                `json:"map_available"`
	Properties   map[string]property `json:"properties"`
	Timestamp    float64             `json:"timestamp"`
}
type getter interface {
	Get(context.Context, device, byte, bool) ([]reply, error)
}

func collectDevice(ctx context.Context, c getter, d device, include, exclude []byte, detect bool) collection {
	var mapped []byte
	if detect {
		responses, err := c.Get(ctx, d, 0x9F, false)
		if err == nil && len(responses) > 0 && responses[0].ESV == 0x72 {
			mapped, _ = decodeMap(responses[0].Value)
		}
	}
	result := collection{Address: d.Address, EOJ: hex.EncodeToString(d.EOJ[:]), MapAvailable: mapped != nil, Properties: map[string]property{}}
	for _, epc := range selectProperties(mapped, include, exclude, detect) {
		if ctx.Err() != nil {
			break
		}
		responses, err := c.Get(ctx, d, epc, false)
		p := property{Status: "timeout"}
		if err != nil {
			p.Status = "error"
		} else if len(responses) > 0 {
			r := responses[0]
			p.Status = "unavailable"
			if r.ESV == 0x72 && len(r.Value) > 0 {
				p.Status = "ok"
				p.Value = hex.EncodeToString(r.Value)
			}
		}
		result.Properties[fmt.Sprintf("%02X", epc)] = p
	}
	result.Timestamp = float64(time.Now().UnixNano()) / 1e9
	return result
}
