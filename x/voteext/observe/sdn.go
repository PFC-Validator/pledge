package observe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// SDNParser is the parser of SDNFile.
	SDNParser = "ofac-sdn-xml/1"
	// SDNCategory is the category of every record that SDNFile returns.
	SDNCategory = "SDN"

	walletTypePrefix = "Digital Currency Address - "
)

var digestPattern = regexp.MustCompile(`\b[0-9a-fA-F]{64}\b`)

// SDNFile reads a local copy of OFAC's SDN list in the sdn.xml format:
//
//	sdnList
//	  publshInformation: Publish_Date (month/day/year), Record_Count
//	  sdnEntry…: uid, idList: id…: idType, idNumber
//
// A wallet is an id whose type is "Digital Currency Address - " and a
// currency. Only the mapped currencies are read. The others are counted.
//
// The publication number is the publication date, year first. A second
// publication on one day therefore has the same number, and its changes wait
// for the next day's.
type SDNFile struct {
	Source, File string
	// DigestFile holds the SHA-256 that was published for the file. The file
	// is refused without a match.
	DigestFile string
	// Networks maps a currency, such as "ETH", to its network.
	Networks map[string]Network
	// Simulated marks a file that OFAC did not publish.
	Simulated bool
}

func (f SDNFile) Name() string { return "sdn-file:" + f.Source }

func (f SDNFile) Read(ctx context.Context) (Observations, error) {
	b, err := readFile(f.File)
	if err != nil {
		return Observations{}, err
	}
	published, err := readFile(f.DigestFile)
	if err != nil {
		return Observations{}, err
	}
	digest := sha256.Sum256(b)
	if got := digestPattern.Find(published); !strings.EqualFold(string(got), hex.EncodeToString(digest[:])) {
		return Observations{}, fmt.Errorf("the digest of %s does not match the published one", f.File)
	}
	l := List{Source: f.Source, Parser: SDNParser, Digest: digest[:], Skipped: map[string]int{}, Simulated: f.Simulated}
	if err := f.parse(ctx, b, &l); err != nil {
		return Observations{}, err
	}
	return Observations{Lists: []List{l}}, l.canonical()
}

type sdnPublication struct {
	Date  string `xml:"Publish_Date"`
	Count string `xml:"Record_Count"`
}

type sdnEntry struct {
	UID string `xml:"uid"`
	IDs []struct {
		Type   string `xml:"idType"`
		Number string `xml:"idNumber"`
	} `xml:"idList>id"`
}

// parse goes through the whole document. A document that ends early or holds
// another number of entries than it says is refused, because a missing entry
// looks the same as a removed one.
func (f SDNFile) parse(ctx context.Context, b []byte, l *List) error {
	d := xml.NewDecoder(bytes.NewReader(b))
	depth, entries, count := 0, 0, -1
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch t := token.(type) {
		case xml.EndElement:
			depth--
		case xml.StartElement:
			switch {
			case depth == 0 && t.Name.Local == "sdnList":
				depth++
			case depth == 1 && t.Name.Local == "publshInformation" && count < 0:
				var p sdnPublication
				if err := d.DecodeElement(&p, &t); err != nil {
					return err
				}
				date, err := time.Parse("1/2/2006", strings.TrimSpace(p.Date))
				if err != nil {
					return err
				}
				y, m, day := date.Date()
				l.Publication = uint64(y*10_000 + int(m)*100 + day)
				if count, err = strconv.Atoi(strings.TrimSpace(p.Count)); err != nil {
					return err
				}
			case depth == 1 && t.Name.Local == "sdnEntry":
				var e sdnEntry
				if err := d.DecodeElement(&e, &t); err != nil {
					return err
				}
				entries++
				if err := f.add(e, l); err != nil {
					return err
				}
			default:
				return fmt.Errorf("element %s is not part of the format", t.Name.Local)
			}
		}
	}
	if count < 1 || entries != count {
		return fmt.Errorf("the file has %d entries and says %d", entries, count)
	}
	return nil
}

func (f SDNFile) add(e sdnEntry, l *List) error {
	for _, id := range e.IDs {
		currency, ok := strings.CutPrefix(strings.TrimSpace(id.Type), walletTypePrefix)
		if !ok {
			continue
		}
		network, ok := f.Networks[currency]
		if !ok {
			l.Skipped[currency]++
			continue
		}
		address, err := network.Parse(strings.TrimSpace(id.Number))
		if err != nil {
			return fmt.Errorf("entry %s: %w", e.UID, err)
		}
		l.Records = append(l.Records, Record{Network: network.ID, Address: address, ID: strings.TrimSpace(e.UID), Category: SDNCategory})
	}
	return nil
}
