package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"time"
)

const (
	serviceGet                 byte = 0x62
	serviceGetResponse         byte = 0x72
	serviceGetUnavailable      byte = 0x52
	propertyOperationStatus    byte = 0x80
	propertyIdentifier         byte = 0x83
	propertyManufacturerCode   byte = 0x8A
	propertyProductCode        byte = 0x8C
	propertySerialNumber       byte = 0x8D
	propertyPower              byte = 0x84
	propertyEnergy             byte = 0x85
	propertyFaultStatus        byte = 0x88
	propertyPowerSaving        byte = 0x8F
	propertyGetMap             byte = 0x9F
	propertyFanSpeed           byte = 0xA0
	propertyOperationMode      byte = 0xB0
	propertyTargetTemperature  byte = 0xB3
	propertyRoomTemperature    byte = 0xBB
	propertyOutdoorTemperature byte = 0xBE
	propertyInstanceList       byte = 0xD6
)

var controllerObject = objectCode{ClassGroup: 0x05, Class: 0xFF, Instance: 0x01}
var nodeProfileObject = objectCode{ClassGroup: 0x0E, Class: 0xF0, Instance: 0x01}
var multicast = net.IPv4(224, 0, 23, 0)

// AIF Ver.1.10 tables 2-3 and 2-4 require Get support for these
// monitoring properties. Optional power/energy/outdoor readings are detected.
var defaultFallbackProperties = []byte{
	propertyOperationStatus, propertyFaultStatus, propertyPowerSaving,
	propertyFanSpeed, propertyOperationMode, propertyTargetTemperature,
	propertyRoomTemperature,
}
var errResponseTimeout = errors.New("property response timed out")
var errPropertyUnavailable = errors.New("property unavailable")

type objectCode struct {
	ClassGroup byte
	Class      byte
	Instance   byte
}

func (object objectCode) Bytes() []byte {
	return []byte{object.ClassGroup, object.Class, object.Instance}
}

func (object objectCode) IsAirConditioner() bool {
	return object.ClassGroup == 0x01 && object.Class == 0x30 && object.Instance >= 1 && object.Instance <= 0x7F
}

type deviceEndpoint struct {
	IPAddress string
	Object    objectCode
}

type propertyResponse struct {
	Device      deviceEndpoint
	ServiceCode byte
	Data        []byte
}

type frame struct {
	TransactionID     uint16
	SourceObject      objectCode
	DestinationObject objectCode
	ServiceCode       byte
	Properties        map[byte][]byte
}

type getRequest struct {
	TransactionID     uint16
	SourceObject      objectCode
	DestinationObject objectCode
	PropertyCode      byte
}

func (request getRequest) Bytes() []byte {
	raw := []byte{0x10, 0x81, 0, 0}
	binary.BigEndian.PutUint16(raw[2:], request.TransactionID)
	raw = append(raw, request.SourceObject.Bytes()...)
	raw = append(raw, request.DestinationObject.Bytes()...)
	return append(raw, serviceGet, 1, request.PropertyCode, 0)
}

type propertySelection struct {
	AutoDetect bool
	Explicit   []byte
	Fallback   []byte
	Exclude    []byte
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
func decodePropertyMap(raw []byte) ([]byte, error) {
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
func (selection propertySelection) Resolve(detectedProperties []byte) []byte {
	requested := selection.Explicit
	if selection.AutoDetect {
		requested = detectedProperties
		if requested == nil {
			requested = selection.Fallback
		}
	}
	selected := map[byte]bool{}
	for _, propertyCode := range requested {
		selected[propertyCode] = true
	}
	for _, propertyCode := range selection.Exclude {
		delete(selected, propertyCode)
	}
	result := make([]byte, 0, len(selected))
	for propertyCode := range selected {
		result = append(result, propertyCode)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}
func parseFrame(raw []byte) (frame, error) {
	var f frame
	if len(raw) < 12 || raw[0] != 0x10 || raw[1] != 0x81 {
		return f, errors.New("invalid ECHONET header")
	}
	f.TransactionID = binary.BigEndian.Uint16(raw[2:4])
	f.SourceObject = objectCode{ClassGroup: raw[4], Class: raw[5], Instance: raw[6]}
	f.DestinationObject = objectCode{ClassGroup: raw[7], Class: raw[8], Instance: raw[9]}
	f.ServiceCode = raw[10]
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
func parseTarget(value string) (deviceEndpoint, error) {
	parts := strings.Split(value, "/")
	d := deviceEndpoint{IPAddress: parts[0], Object: objectCode{ClassGroup: 0x01, Class: 0x30, Instance: 0x01}}
	if ip := net.ParseIP(d.IPAddress); ip == nil || ip.To4() == nil {
		return d, errors.New("target must be IPv4[/013001]")
	}
	d.IPAddress = net.ParseIP(d.IPAddress).To4().String()
	if len(parts) > 2 {
		return d, errors.New("invalid target")
	}
	if len(parts) == 2 {
		raw, err := hex.DecodeString(parts[1])
		if err != nil || len(raw) != 3 {
			return d, errors.New("invalid EOJ")
		}
		d.Object = objectCode{ClassGroup: raw[0], Class: raw[1], Instance: raw[2]}
	}
	if !d.Object.IsAirConditioner() {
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
	conn                          *net.UDPConn
	responseTimeout, requestDelay time.Duration
	lastRequest                   time.Time
	transactionID                 uint16
}

type clientOptions struct {
	BindAddress        string
	Interface          string
	ListenPort         int
	JoinMulticastGroup bool
	ResponseTimeout    time.Duration
	RequestDelay       time.Duration
}

func newClient(options clientOptions) (*client, error) {
	if ip := net.ParseIP(options.BindAddress); ip == nil || ip.To4() == nil {
		return nil, errors.New("bind must be an IPv4 address")
	}
	if options.Interface == "" && options.BindAddress != "0.0.0.0" {
		options.Interface = options.BindAddress
	}
	networkInterface, interfaceIP, err := interfaceFor(options.Interface)
	if err != nil {
		return nil, err
	}
	var connection *net.UDPConn
	if options.JoinMulticastGroup {
		connection, err = net.ListenMulticastUDP("udp4", networkInterface, &net.UDPAddr{IP: multicast, Port: options.ListenPort})
	} else {
		connection, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(options.BindAddress), Port: options.ListenPort})
	}
	if err != nil {
		return nil, err
	}
	if options.JoinMulticastGroup {
		if err = configureMulticast(connection, interfaceIP); err != nil {
			connection.Close()
			return nil, err
		}
	}
	return &client{
		conn:            connection,
		responseTimeout: options.ResponseTimeout,
		requestDelay:    options.RequestDelay,
	}, nil
}

type propertyQuery struct {
	Device                   deviceEndpoint
	PropertyCode             byte
	WaitForMultipleResponses bool
}

func (c *client) ReadProperty(ctx context.Context, target deviceEndpoint, propertyCode byte) (propertyResponse, error) {
	responses, err := c.exchange(ctx, propertyQuery{Device: target, PropertyCode: propertyCode})
	if err != nil {
		return propertyResponse{}, err
	}
	if len(responses) == 0 {
		return propertyResponse{}, errResponseTimeout
	}
	return responses[0], nil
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
func (c *client) exchange(ctx context.Context, query propertyQuery) ([]propertyResponse, error) {
	if err := wait(ctx, c.requestDelay-time.Since(c.lastRequest)); err != nil {
		return nil, err
	}
	c.transactionID++
	request := getRequest{
		TransactionID:     c.transactionID,
		SourceObject:      controllerObject,
		DestinationObject: query.Device.Object,
		PropertyCode:      query.PropertyCode,
	}
	raw := request.Bytes()
	if _, err := c.conn.WriteToUDP(raw, &net.UDPAddr{IP: net.ParseIP(query.Device.IPAddress), Port: 3610}); err != nil {
		return nil, err
	}
	c.lastRequest = time.Now()
	deadline := c.lastRequest.Add(c.responseTimeout)
	if stop, ok := ctx.Deadline(); ok && stop.Before(deadline) {
		deadline = stop
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	var results []propertyResponse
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
		value, ok := f.Properties[query.PropertyCode]
		if !ok || f.TransactionID != c.transactionID || f.DestinationObject != controllerObject || (f.ServiceCode != serviceGetResponse && f.ServiceCode != serviceGetUnavailable) {
			continue
		}
		if query.WaitForMultipleResponses {
			if f.SourceObject != nodeProfileObject {
				continue
			}
		} else if peer.IP.String() != query.Device.IPAddress || f.SourceObject != query.Device.Object {
			continue
		}
		results = append(results, propertyResponse{Device: deviceEndpoint{IPAddress: peer.IP.String(), Object: f.SourceObject}, ServiceCode: f.ServiceCode, Data: value})
		if !query.WaitForMultipleResponses {
			return results, nil
		}
	}
}
func (c *client) DiscoverAirConditioners(ctx context.Context) ([]deviceEndpoint, error) {
	found := map[deviceEndpoint]bool{}
	for attempt := 0; attempt < 2; attempt++ {
		replies, err := c.exchange(ctx, propertyQuery{
			Device:                   deviceEndpoint{IPAddress: multicast.String(), Object: nodeProfileObject},
			PropertyCode:             propertyInstanceList,
			WaitForMultipleResponses: true,
		})
		if err != nil {
			return nil, err
		}
		for _, r := range replies {
			if r.ServiceCode != serviceGetResponse || len(r.Data) == 0 || len(r.Data) != 1+3*int(r.Data[0]) {
				continue
			}
			for offset := 1; offset < len(r.Data); offset += 3 {
				object := objectCode{ClassGroup: r.Data[offset], Class: r.Data[offset+1], Instance: r.Data[offset+2]}
				if object.IsAirConditioner() {
					found[deviceEndpoint{IPAddress: r.Device.IPAddress, Object: object}] = true
				}
			}
		}
	}
	result := make([]deviceEndpoint, 0, len(found))
	for d := range found {
		result = append(result, d)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].IPAddress != result[j].IPAddress {
			return result[i].IPAddress < result[j].IPAddress
		}
		return bytes.Compare(result[i].Object.Bytes(), result[j].Object.Bytes()) < 0
	})
	return result, nil
}

type propertyReading struct {
	Status string `json:"status"`
	Value  string `json:"value"`
	Error  string `json:"error,omitempty"`
}
type deviceIdentity struct {
	ID string `json:"id"`
}

type identitySource string

const (
	identityIdentificationNumber identitySource = "identification_number"
	identitySerialNumber         identitySource = "serial_number"
	identityIPAddress            identitySource = "ip_address"
)

var defaultIdentitySources = []identitySource{
	identityIdentificationNumber, identitySerialNumber, identityIPAddress,
}

type collectionOptions struct {
	Properties      propertySelection
	IdentitySources []identitySource
}

func parseIdentitySources(value string) ([]identitySource, error) {
	var sources []identitySource
	seen := map[identitySource]bool{}
	for _, name := range strings.Split(value, ",") {
		source := identitySource(strings.ToLower(strings.TrimSpace(name)))
		switch source {
		case identityIdentificationNumber, identitySerialNumber, identityIPAddress:
		default:
			return nil, fmt.Errorf("unknown identity source %q; use identification_number, serial_number, or ip_address", name)
		}
		if !seen[source] {
			sources = append(sources, source)
			seen[source] = true
		}
	}
	return sources, nil
}

type propertyReadResult struct {
	Response propertyResponse
	Err      error
}

// Identity sources and selected measurements may require the same properties.
// Keep each response, including failures, for this device's collection only.
type devicePropertyReader struct {
	source   propertyReader
	endpoint deviceEndpoint
	results  map[byte]propertyReadResult
}

func (reader *devicePropertyReader) Read(ctx context.Context, propertyCode byte) (propertyResponse, error) {
	if result, found := reader.results[propertyCode]; found {
		return result.Response, result.Err
	}
	response, err := reader.source.ReadProperty(ctx, reader.endpoint, propertyCode)
	if err == nil && (response.ServiceCode != serviceGetResponse || len(response.Data) == 0) {
		err = fmt.Errorf("%w: response service=0x%02X, payload length=%d", errPropertyUnavailable, response.ServiceCode, len(response.Data))
	}
	if err != nil {
		err = fmt.Errorf("read property address=%s object=%X epc=0x%02X: %w", reader.endpoint.IPAddress, reader.endpoint.Object.Bytes(), propertyCode, err)
		if !errors.Is(err, context.Canceled) {
			log.Printf("Property read failed: %v", err)
		}
	}
	if reader.results == nil {
		reader.results = map[byte]propertyReadResult{}
	}
	reader.results[propertyCode] = propertyReadResult{Response: response, Err: err}
	return response, err
}

func readIdentityASCII(ctx context.Context, reader *devicePropertyReader, propertyCode byte) string {
	response, err := reader.Read(ctx, propertyCode)
	if err != nil || response.ServiceCode != serviceGetResponse || len(response.Data) != 12 {
		return ""
	}
	value := strings.Trim(string(response.Data), "\x00 ")
	for _, character := range value {
		if character < 0x20 || character > 0x7E {
			return ""
		}
	}
	return value
}

func resolveDeviceIdentity(ctx context.Context, reader *devicePropertyReader, sources []identitySource) deviceIdentity {
	for _, source := range sources {
		if ctx.Err() != nil {
			break
		}
		switch source {
		case identityIdentificationNumber:
			response, err := reader.Read(ctx, propertyIdentifier)
			// The manufacturer-assigned form can identify an object across IP
			// changes. Unset and random-number forms are unsuitable here.
			if err == nil && response.ServiceCode == serviceGetResponse && len(response.Data) == 17 && response.Data[0] == 0xFE {
				return deviceIdentity{ID: hex.EncodeToString(response.Data)}
			}
		case identitySerialNumber:
			serial := readIdentityASCII(ctx, reader, propertySerialNumber)
			if serial == "" {
				continue
			}
			manufacturer, err := reader.Read(ctx, propertyManufacturerCode)
			if err != nil || manufacturer.ServiceCode != serviceGetResponse || len(manufacturer.Data) != 3 {
				continue
			}
			product := readIdentityASCII(ctx, reader, propertyProductCode)
			if product == "" {
				continue
			}
			// Serial numbers are scoped by manufacturer and product, not
			// assumed globally unique across arbitrary appliances.
			identifier := fmt.Sprintf("serial:%x:%x:%x", manufacturer.Data, product, serial)
			return deviceIdentity{ID: identifier}
		case identityIPAddress:
			if reader.endpoint.IPAddress != "" {
				return deviceIdentity{ID: reader.endpoint.IPAddress}
			}
		}
	}
	return deviceIdentity{}
}

type deviceCollection struct {
	Identity         deviceIdentity             `json:"identity"`
	IPAddress        string                     `json:"address"`
	ObjectCode       string                     `json:"eoj"`
	MapAvailable     bool                       `json:"map_available"`
	PropertyMapError string                     `json:"property_map_error,omitempty"`
	IdentityError    string                     `json:"identity_error,omitempty"`
	Properties       map[string]propertyReading `json:"properties"`
	Timestamp        float64                    `json:"timestamp"`
}
type propertyReader interface {
	ReadProperty(ctx context.Context, target deviceEndpoint, propertyCode byte) (propertyResponse, error)
}

func (result deviceCollection) Successful() bool {
	if result.Identity.ID == "" || len(result.Properties) == 0 {
		return false
	}
	for _, reading := range result.Properties {
		if reading.Status != "ok" {
			return false
		}
	}
	return true
}

func collectDevice(ctx context.Context, source propertyReader, target deviceEndpoint, options collectionOptions) deviceCollection {
	reader := &devicePropertyReader{source: source, endpoint: target}
	identity := resolveDeviceIdentity(ctx, reader, options.IdentitySources)
	selection := options.Properties
	var detectedProperties []byte
	var mapError error
	if selection.AutoDetect {
		response, err := reader.Read(ctx, propertyGetMap)
		mapError = err
		if err == nil {
			detectedProperties, mapError = decodePropertyMap(response.Data)
			if mapError != nil {
				mapError = fmt.Errorf("decode property map address=%s object=%X epc=0x%02X: %w", target.IPAddress, target.Object.Bytes(), propertyGetMap, mapError)
				log.Printf("Property detection failed; using fallback properties: %v", mapError)
			}
		}
	}
	result := deviceCollection{
		Identity:     identity,
		IPAddress:    target.IPAddress,
		ObjectCode:   hex.EncodeToString(target.Object.Bytes()),
		MapAvailable: detectedProperties != nil,
		Properties:   map[string]propertyReading{},
	}
	if mapError != nil {
		result.PropertyMapError = mapError.Error()
	}
	if identity.ID == "" && ctx.Err() == nil {
		result.IdentityError = fmt.Sprintf("identify device address=%s object=%X: no usable identifier from configured sources %v", target.IPAddress, target.Object.Bytes(), options.IdentitySources)
		log.Printf("Device identification failed: %s", result.IdentityError)
	}
	for _, propertyCode := range selection.Resolve(detectedProperties) {
		if ctx.Err() != nil {
			break
		}
		response, err := reader.Read(ctx, propertyCode)
		reading := propertyReading{Status: "ok"}
		switch {
		case errors.Is(err, errResponseTimeout):
			reading.Status = "timeout"
		case errors.Is(err, errPropertyUnavailable):
			reading.Status = "unavailable"
		case err != nil:
			reading.Status = "error"
		default:
			reading.Value = hex.EncodeToString(response.Data)
		}
		if err != nil {
			reading.Error = err.Error()
		}
		result.Properties[fmt.Sprintf("%02X", propertyCode)] = reading
	}
	result.Timestamp = float64(time.Now().UnixNano()) / 1e9
	return result
}
