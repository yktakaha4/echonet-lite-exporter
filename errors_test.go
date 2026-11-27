package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestReadFailuresRetainCauseAndContext(t *testing.T) {
	transportError := errors.New("network unreachable")
	cases := []struct {
		name     string
		response []propertyResponse
		failure  error
		want     error
	}{
		{name: "timeout", failure: errResponseTimeout, want: errResponseTimeout},
		{name: "transport", failure: transportError, want: transportError},
		{name: "negative response", response: []propertyResponse{{ServiceCode: serviceGetUnavailable}}, want: errPropertyUnavailable},
		{name: "empty response", response: []propertyResponse{{ServiceCode: serviceGetResponse}}, want: errPropertyUnavailable},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			source := &fakePropertyReader{answer: func(byte) ([]propertyResponse, error) { return tt.response, tt.failure }}
			reader := &devicePropertyReader{source: source, endpoint: deviceEndpoint{IPAddress: "192.0.2.1", Object: objectCode{ClassGroup: 1, Class: 0x30, Instance: 1}}}
			_, err := reader.Read(context.Background(), propertyRoomTemperature)
			if !errors.Is(err, tt.want) {
				t.Fatalf("lost original error: %v", err)
			}
			for _, detail := range []string{"address=192.0.2.1", "object=013001", "epc=0xBB", tt.want.Error()} {
				if !strings.Contains(err.Error(), detail) {
					t.Fatalf("missing %q: %v", detail, err)
				}
			}
			if !strings.Contains(logs.String(), err.Error()) {
				t.Fatal("failure missing from log")
			}
			reader.Read(context.Background(), propertyRoomTemperature)
			if len(source.calls) != 1 || strings.Count(logs.String(), "Property read failed") != 1 {
				t.Fatal("cached failure was requested or logged twice")
			}
		})
	}
}

func TestMapFailureHasDetailsAndDoesNotDiscardOtherValues(t *testing.T) {
	endpoint := deviceEndpoint{IPAddress: "192.0.2.1", Object: objectCode{ClassGroup: 1, Class: 0x30, Instance: 1}}
	source := &fakePropertyReader{answer: func(code byte) ([]propertyResponse, error) {
		switch code {
		case propertyGetMap:
			return []propertyResponse{{ServiceCode: serviceGetResponse, Data: []byte{3, 0x80}}}, nil
		case propertyRoomTemperature:
			return nil, errResponseTimeout
		default:
			return []propertyResponse{{ServiceCode: serviceGetResponse, Data: []byte{21}}}, nil
		}
	}}
	result := collectDevice(context.Background(), source, endpoint, collectionOptions{
		Properties:      propertySelection{AutoDetect: true, Fallback: []byte{propertyRoomTemperature, propertyOutdoorTemperature}},
		IdentitySources: []identitySource{identityIPAddress},
	})
	if result.MapAvailable || !strings.Contains(result.PropertyMapError, "decode property map address=192.0.2.1 object=013001 epc=0x9F") {
		t.Fatal(result)
	}
	if result.Properties["BB"].Status != "timeout" || !strings.Contains(result.Properties["BB"].Error, "epc=0xBB") || result.Properties["BE"].Status != "ok" {
		t.Fatal(result)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"property_map_error"`) || !strings.Contains(string(encoded), `"error"`) {
		t.Fatal(string(encoded))
	}
	snapshot := &state{}
	snapshot.replace([]deviceCollection{result}, nil)
	if snapshot.Success || snapshot.Last == 0 {
		t.Fatal("partial failure reported as overall success, or missing attempt time")
	}
	metrics := renderMetrics(snapshot.Devices, snapshot.Last, snapshot.Success)
	if !strings.Contains(metrics, "echonet_collection_success 0") || !strings.Contains(metrics, "echonet_outdoor_temperature_celsius{") {
		t.Fatal(metrics)
	}
}

func TestCollectionSuccessRequiresDevicesIdentityAndAllSelectedReads(t *testing.T) {
	complete := deviceCollection{Identity: deviceIdentity{ID: "test-device"}, Properties: map[string]propertyReading{"BB": {Status: "ok", Value: "15"}}}
	partial := deviceCollection{Identity: complete.Identity, Properties: map[string]propertyReading{"BB": {Status: "ok", Value: "15"}, "BE": {Status: "timeout"}}}
	cases := []struct {
		name           string
		devices        []deviceCollection
		discoveryError error
		want           bool
	}{
		{name: "complete", devices: []deviceCollection{complete}, want: true},
		{name: "partial", devices: []deviceCollection{complete, partial}},
		{name: "none"},
		{name: "no properties", devices: []deviceCollection{{Identity: complete.Identity}}},
		{name: "unidentified", devices: []deviceCollection{{Properties: complete.Properties}}},
		{name: "discovery failure", devices: []deviceCollection{complete}, discoveryError: errors.New("discovery socket failed")},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			snapshot := &state{Last: 1}
			snapshot.replace(tt.devices, tt.discoveryError)
			if snapshot.Success != tt.want || snapshot.Last <= 1 {
				t.Fatal(snapshot.Success, snapshot.Last)
			}
		})
	}
}

func TestSuccessfulFallbackDoesNotRequirePropertyMap(t *testing.T) {
	source := &fakePropertyReader{answer: func(code byte) ([]propertyResponse, error) {
		if code == propertyGetMap {
			return nil, errResponseTimeout
		}
		return []propertyResponse{{ServiceCode: serviceGetResponse, Data: []byte{21}}}, nil
	}}
	result := collectDevice(context.Background(), source, deviceEndpoint{IPAddress: "192.0.2.1"}, collectionOptions{
		Properties:      propertySelection{AutoDetect: true, Fallback: []byte{propertyRoomTemperature}},
		IdentitySources: []identitySource{identityIPAddress},
	})
	if !result.Successful() || result.PropertyMapError == "" || result.MapAvailable {
		t.Fatal(result)
	}
}

type discoveryRecoveryClient struct {
	snapshot        *state
	cancel          context.CancelFunc
	calls           int
	previousSuccess []bool
	addresses       []string
}

func (c *discoveryRecoveryClient) DiscoverAirConditioners(context.Context) ([]deviceEndpoint, error) {
	c.calls++
	if c.calls > 1 {
		c.previousSuccess = append(c.previousSuccess, c.snapshot.Success)
	}
	switch c.calls {
	case 1:
		return []deviceEndpoint{{IPAddress: "192.0.2.1", Object: objectCode{ClassGroup: 1, Class: 0x30, Instance: 1}}}, nil
	case 2:
		return nil, errors.New("temporary discovery error")
	case 3:
		return []deviceEndpoint{{IPAddress: "192.0.2.2", Object: objectCode{ClassGroup: 1, Class: 0x30, Instance: 1}}}, nil
	default:
		c.cancel()
		return nil, context.Canceled
	}
}
func (c *discoveryRecoveryClient) ReadProperty(_ context.Context, target deviceEndpoint, _ byte) (propertyResponse, error) {
	c.addresses = append(c.addresses, target.IPAddress)
	return propertyResponse{ServiceCode: serviceGetResponse, Data: []byte{21}}, nil
}
func TestDiscoveryFailureKeepsKnownDevicesAndRecovers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	snapshot := &state{}
	source := &discoveryRecoveryClient{snapshot: snapshot, cancel: cancel}
	cfg := config{Interval: time.Millisecond, DiscoveryInterval: time.Millisecond, Collection: collectionOptions{
		Properties: propertySelection{Explicit: []byte{propertyRoomTemperature}}, IdentitySources: []identitySource{identityIPAddress},
	}}
	runWorker(ctx, source, cfg, snapshot)
	if !reflect.DeepEqual(source.previousSuccess, []bool{true, false, true}) {
		t.Fatal(source.previousSuccess)
	}
	if !reflect.DeepEqual(source.addresses, []string{"192.0.2.1", "192.0.2.1", "192.0.2.2"}) {
		t.Fatal(source.addresses)
	}
	if snapshot.Devices[0].IPAddress != "192.0.2.2" {
		t.Fatal("new address was not adopted")
	}
}

func TestCanceledReadsAreNotLoggedAsFailures(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	source := &fakePropertyReader{answer: func(byte) ([]propertyResponse, error) { return nil, fmt.Errorf("socket closed: %w", context.Canceled) }}
	reader := &devicePropertyReader{source: source}
	_, err := reader.Read(context.Background(), propertyRoomTemperature)
	if !errors.Is(err, context.Canceled) || logs.Len() != 0 {
		t.Fatal(err, logs.String())
	}
}
