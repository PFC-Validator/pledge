package observe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const maxFile = 256 << 20

// readFile refuses a file over the limit.
func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err == nil && len(b) > maxFile {
		err = fmt.Errorf("%s is too large", path)
	}
	return b, err
}

// decode refuses unknown fields and anything after the document.
func decode(b []byte, into any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("there is more after the document")
	}
	return nil
}

// FixturePrices reads made-up prices from a JSON file:
//
//	{"quotes": [{"base": "LUNA", "quote": "USD", "price": "0.5", "observed_at": 1800000000}]}
//
// observed_at may be "now", so that a rehearsal can run on one file.
type FixturePrices struct{ Source, File string }

func (f FixturePrices) Name() string { return "fixture-prices:" + f.Source }

func (f FixturePrices) Read(context.Context) (Observations, error) {
	b, err := readFile(f.File)
	if err != nil {
		return Observations{}, err
	}
	var doc struct {
		Quotes []struct {
			Base       string          `json:"base"`
			Quote      string          `json:"quote"`
			Price      json.RawMessage `json:"price"`
			ObservedAt json.RawMessage `json:"observed_at"`
		} `json:"quotes"`
	}
	if err := decode(b, &doc); err != nil {
		return Observations{}, err
	}
	var o Observations
	for _, q := range doc.Quotes {
		at := time.Now().Unix()
		if string(q.ObservedAt) != `"now"` {
			if err := json.Unmarshal(q.ObservedAt, &at); err != nil {
				return Observations{}, fmt.Errorf("observed_at of %s/%s: %w", q.Base, q.Quote, err)
			}
		}
		// Providers write a price as a number or as a string.
		price := strings.Trim(string(q.Price), `"`)
		o.Quotes = append(o.Quotes, Quote{Source: f.Source, Base: q.Base, Quote: q.Quote, Price: price, ObservedAt: at, Simulated: true})
	}
	return o, o.Validate()
}

// FixtureListParser is the parser of FixtureList.
const FixtureListParser = "fixture-json/1"

// FixtureList reads a made-up wallet list from a JSON file:
//
//	{"publication": 7, "count": 1, "records": [{"network": "eip155:1", "address": "0x…", "id": "r1", "category": "sanctioned"}]}
//
// count has to match, as a sign that the file is complete.
type FixtureList struct {
	Source, File string
	Networks     []Network
}

func (f FixtureList) Name() string { return "fixture-list:" + f.Source }

func (f FixtureList) Read(context.Context) (Observations, error) {
	b, err := readFile(f.File)
	if err != nil {
		return Observations{}, err
	}
	var doc struct {
		Publication uint64 `json:"publication"`
		Count       *int   `json:"count"`
		Records     []struct {
			Network  string `json:"network"`
			Address  string `json:"address"`
			ID       string `json:"id"`
			Category string `json:"category"`
		} `json:"records"`
	}
	if err := decode(b, &doc); err != nil {
		return Observations{}, err
	}
	if doc.Count == nil || *doc.Count != len(doc.Records) {
		return Observations{}, errors.New("the list is incomplete: its count does not match its records")
	}
	digest := sha256.Sum256(b)
	l := List{Source: f.Source, Parser: FixtureListParser, Publication: doc.Publication, Digest: digest[:], Skipped: map[string]int{}, Simulated: true}
	for _, r := range doc.Records {
		network, ok := findNetwork(f.Networks, r.Network)
		if !ok {
			l.Skipped[r.Network]++
			continue
		}
		address, err := network.Parse(r.Address)
		if err != nil {
			return Observations{}, fmt.Errorf("record %s: %w", r.ID, err)
		}
		l.Records = append(l.Records, Record{Network: network.ID, Address: address, ID: r.ID, Category: r.Category})
	}
	return Observations{Lists: []List{l}}, l.canonical()
}
