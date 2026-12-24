// Command observerd is the sidecar that reads prices and wallet lists for a
// validator, outside consensus. It reads local files only: an operator who
// wants a live provider adds a reader for it. Its config is a JSON file:
//
//	{
//	  "listen": "unix:///run/observerd.sock",
//	  "interval_seconds": 5,
//	  "prices": [{"source": "fixture/1", "file": "prices.json"}],
//	  "fixture_lists": [{"source": "demo/list", "file": "list.json", "networks": [{"id": "cosmos:Pledgeway-1", "prefix": "terra"}]}],
//	  "sdn_files": [{"source": "demo/ofac", "file": "sdn.xml", "digest_file": "sdn.xml.sha256",
//	                 "networks": {"ETH": {"id": "eip155:1"}}, "simulated": true}]
//	}
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cosmossdk.io/log/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/terra-money/core/v2/x/voteext/observe"
)

type config struct {
	Listen          string `json:"listen"`
	IntervalSeconds uint32 `json:"interval_seconds"`
	Prices          []struct {
		Source string `json:"source"`
		File   string `json:"file"`
	} `json:"prices"`
	FixtureLists []struct {
		Source   string            `json:"source"`
		File     string            `json:"file"`
		Networks []observe.Network `json:"networks"`
	} `json:"fixture_lists"`
	SDNFiles []struct {
		Source     string                     `json:"source"`
		File       string                     `json:"file"`
		DigestFile string                     `json:"digest_file"`
		Networks   map[string]observe.Network `json:"networks"`
		Simulated  bool                       `json:"simulated"`
	} `json:"sdn_files"`
}

func loadConfig(path string) (config, error) {
	var c config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.IntervalSeconds == 0 {
		return c, errors.New("interval_seconds must be positive")
	}
	return c, nil
}

func (c config) readers() []observe.Reader {
	var readers []observe.Reader
	for _, p := range c.Prices {
		readers = append(readers, observe.FixturePrices{Source: p.Source, File: p.File})
	}
	for _, l := range c.FixtureLists {
		readers = append(readers, observe.FixtureList{Source: l.Source, File: l.File, Networks: l.Networks})
	}
	for _, s := range c.SDNFiles {
		readers = append(readers, observe.SDNFile{Source: s.Source, File: s.File, DigestFile: s.DigestFile, Networks: s.Networks, Simulated: s.Simulated})
	}
	return readers
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	path := flag.String("config", "", "config file")
	flag.Parse()
	c, err := loadConfig(*path)
	if err != nil {
		return err
	}
	collector, err := observe.NewCollector(log.NewLogger(os.Stderr),
		time.Duration(c.IntervalSeconds)*time.Second, time.Minute, c.readers()...)
	if err != nil {
		return err
	}
	registry := prometheus.NewRegistry()
	if err := registry.Register(collector); err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/", observe.Handler(collector))
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	listener, err := observe.Listen(c.Listen)
	if err != nil {
		return err
	}
	collector.Start()
	defer collector.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return server.Shutdown(closing)
}
