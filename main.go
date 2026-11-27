package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"
)

type config struct {
	Targets                                            []deviceEndpoint
	Bind, Interface, Listen                            string
	UDPPort, Port                                      int
	Inspect                                            bool
	Collection                                         collectionOptions
	Interval, DiscoveryInterval, Timeout, RequestDelay time.Duration
}

func parseConfig(args []string, output io.Writer) (config, error) {
	c := config{
		Collection: collectionOptions{
			Properties: propertySelection{
				AutoDetect: true,
				Fallback:   append([]byte(nil), defaultFallbackProperties...),
			},
			IdentitySources: append([]identitySource(nil), defaultIdentitySources...),
		},
	}
	f := flag.NewFlagSet("echonet-lite-exporter", flag.ContinueOnError)
	f.SetOutput(output)
	f.Func("target", "IPv4[/EOJ]; repeatable; disables appliance discovery", func(s string) error {
		d, err := parseTarget(s)
		if err == nil {
			c.Targets = append(c.Targets, d)
		}
		return err
	})
	f.StringVar(&c.Bind, "bind", "0.0.0.0", "UDP bind IPv4 address")
	f.StringVar(&c.Interface, "interface", "", "LAN interface name or local IPv4 address")
	f.IntVar(&c.UDPPort, "udp-port", 3610, "UDP listening port")
	f.Func("properties", "auto (default), or comma-separated hex EPCs to read explicitly", func(value string) error {
		if strings.EqualFold(strings.TrimSpace(value), "auto") {
			c.Collection.Properties.AutoDetect = true
			c.Collection.Properties.Explicit = nil
			return nil
		}
		properties, err := parseEPCs(value)
		if err != nil {
			return err
		}
		if len(properties) == 0 {
			return errors.New("properties must be auto or a nonempty list of hexadecimal EPCs")
		}
		c.Collection.Properties.AutoDetect = false
		c.Collection.Properties.Explicit = properties
		return nil
	})
	f.Func("fallback-properties", "hex EPCs used only when automatic property detection fails; default 80,88,8F,A0,B0,B3,BB; empty disables fallback", func(value string) error {
		properties, err := parseEPCs(value)
		if err == nil {
			c.Collection.Properties.Fallback = properties
		}
		return err
	})
	f.Func("exclude", "hex EPCs to exclude; always takes precedence", func(s string) error {
		v, err := parseEPCs(s)
		if err == nil {
			c.Collection.Properties.Exclude = v
		}
		return err
	})
	f.Func("identity-sources", "ordered identity sources; default identification_number,serial_number,ip_address", func(value string) error {
		sources, err := parseIdentitySources(value)
		if err == nil {
			c.Collection.IdentitySources = sources
		}
		return err
	})

	f.DurationVar(&c.Interval, "interval", time.Minute, "collection interval")
	f.DurationVar(&c.DiscoveryInterval, "discovery-interval", 5*time.Minute, "appliance discovery interval")
	f.DurationVar(&c.Timeout, "timeout", 20*time.Second, "per-request response timeout")
	f.DurationVar(&c.RequestDelay, "request-delay", 100*time.Millisecond, "minimum delay between requests")
	f.StringVar(&c.Listen, "listen", "127.0.0.1", "HTTP bind address")
	f.IntVar(&c.Port, "port", 9806, "HTTP listening port")
	f.BoolVar(&c.Inspect, "inspect", false, "collect once and print raw JSON (may contain device identifiers)")
	if err := f.Parse(args); err != nil {
		return c, err
	}
	if f.NArg() != 0 {
		return c, errors.New("unexpected positional arguments")
	}
	if c.Interval <= 0 || c.DiscoveryInterval <= 0 || c.Timeout <= 0 || c.RequestDelay < 0 {
		return c, errors.New("intervals and timeout must be positive; request-delay must be nonnegative")
	}
	if c.UDPPort < 0 || c.UDPPort > 65535 || c.Port < 0 || c.Port > 65535 {
		return c, errors.New("ports must be in 0..65535")
	}
	unique := map[deviceEndpoint]bool{}
	targets := make([]deviceEndpoint, 0, len(c.Targets))
	for _, d := range c.Targets {
		if !unique[d] {
			unique[d] = true
			targets = append(targets, d)
		}
	}
	c.Targets = targets
	return c, nil
}

type state struct {
	mu      sync.RWMutex
	Devices []deviceCollection
	Last    float64
	Success bool
}

func (s *state) replace(devices []deviceCollection, discoveryError error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Devices = devices
	s.Success = discoveryError == nil && len(devices) > 0
	for _, result := range devices {
		if !result.Successful() {
			s.Success = false
		}
	}
	s.Last = float64(time.Now().UnixNano()) / 1e9
}
func (s *state) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		s.mu.RLock()
		body := renderMetrics(s.Devices, s.Last, s.Success)
		s.mu.RUnlock()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		io.WriteString(w, body)
	})
	mux.HandleFunc("GET /properties", func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		devices := s.Devices
		if devices == nil {
			devices = []deviceCollection{}
		}
		body, err := json.Marshal(devices)
		s.mu.RUnlock()
		if err != nil {
			http.Error(w, "JSON encoding failed", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	})
	return mux
}

type deviceClient interface {
	propertyReader
	DiscoverAirConditioners(ctx context.Context) ([]deviceEndpoint, error)
}

func runWorker(ctx context.Context, source deviceClient, cfg config, snapshot *state) {
	devices := cfg.Targets
	var nextDiscovery time.Time
	for ctx.Err() == nil {
		start := time.Now()
		var discoveryError error
		if len(cfg.Targets) == 0 && !start.Before(nextDiscovery) {
			var discovered []deviceEndpoint
			discovered, discoveryError = source.DiscoverAirConditioners(ctx)
			if discoveryError == nil {
				devices = discovered
				nextDiscovery = start.Add(cfg.DiscoveryInterval)
			} else {
				nextDiscovery = start.Add(cfg.Interval)
				if ctx.Err() == nil {
					log.Printf("Device discovery failed; retrying next collection: %v", discoveryError)
				}
			}
		}
		fresh := make([]deviceCollection, 0, len(devices))
		for _, target := range devices {
			if ctx.Err() != nil {
				return
			}
			fresh = append(fresh, collectDevice(ctx, source, target, cfg.Collection))
		}
		if ctx.Err() != nil {
			return
		}
		snapshot.replace(fresh, discoveryError)
		if wait(ctx, cfg.Interval-time.Since(start)) != nil {
			return
		}
	}
}
func run(ctx context.Context, args []string, output, errOutput io.Writer) error {
	cfg, err := parseConfig(args, errOutput)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("parse configuration: %w", err)
	}
	c, err := newClient(clientOptions{
		BindAddress:        cfg.Bind,
		Interface:          cfg.Interface,
		ListenPort:         cfg.UDPPort,
		JoinMulticastGroup: len(cfg.Targets) == 0,
		ResponseTimeout:    cfg.Timeout,
		RequestDelay:       cfg.RequestDelay,
	})
	if err != nil {
		return fmt.Errorf("initialize ECHONET Lite client: %w", err)
	}
	defer c.conn.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Closing the socket interrupts pending UDP reads during shutdown.
	go func() { <-ctx.Done(); c.conn.Close() }()
	if cfg.Inspect {
		devices := cfg.Targets
		if len(devices) == 0 {
			devices, err = c.DiscoverAirConditioners(ctx)
			if err != nil {
				return err
			}
		}
		result := make([]deviceCollection, 0, len(devices))
		for _, d := range devices {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			result = append(result, collectDevice(ctx, c, d, cfg.Collection))
		}
		enc := json.NewEncoder(output)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(cfg.Listen, strconv.Itoa(cfg.Port)))
	if err != nil {
		return err
	}
	s := &state{}
	server := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	done := make(chan struct{})
	go func() { defer close(done); runWorker(ctx, c, cfg, s) }()
	go func() {
		<-ctx.Done()
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		server.Shutdown(shutdownCtx)
	}()
	err = server.Serve(listener)
	cancel()
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
