package ceremony

import (
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/drand/kyber"
	"github.com/drand/kyber/share/dkg"
)

// The library leaves the encoding of its messages to the caller. These are the
// same structures with their points and scalars in hex.
type (
	dealJSON struct {
		To     uint32 `json:"to"`
		Cipher []byte `json:"encrypted_share"`
	}
	dealsJSON struct {
		From        uint32     `json:"from"`
		Commitments []string   `json:"commitments"`
		Deals       []dealJSON `json:"deals"`
		Session     []byte     `json:"session"`
		Signature   []byte     `json:"signature"`
	}
	justificationJSON struct {
		To    uint32 `json:"to"`
		Share string `json:"share"`
	}
	justificationsJSON struct {
		From           uint32              `json:"from"`
		Justifications []justificationJSON `json:"justifications"`
		Session        []byte              `json:"session"`
		Signature      []byte              `json:"signature"`
	}
)

type binary interface{ MarshalBinary() ([]byte, error) }

func text(v binary) string {
	b, err := v.MarshalBinary()
	if err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// encode cannot fail for the structures of this file.
func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func encodeDeals(d *dkg.DealBundle) []byte {
	out := dealsJSON{From: d.DealerIndex, Session: d.SessionID, Signature: d.Signature}
	for _, p := range d.Public {
		out.Commitments = append(out.Commitments, text(p))
	}
	for _, x := range d.Deals {
		out.Deals = append(out.Deals, dealJSON{To: x.ShareIndex, Cipher: x.EncryptedShare})
	}
	return encode(out)
}

func decodeDeals(b []byte) (*dkg.DealBundle, error) {
	var in dealsJSON
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	d := &dkg.DealBundle{DealerIndex: in.From, SessionID: in.Session, Signature: in.Signature, Public: []kyber.Point{}}
	for _, s := range in.Commitments {
		p, err := decodePoint(s)
		if err != nil {
			return nil, err
		}
		d.Public = append(d.Public, p)
	}
	for _, x := range in.Deals {
		d.Deals = append(d.Deals, dkg.Deal{ShareIndex: x.To, EncryptedShare: x.Cipher})
	}
	return d, nil
}

func encodeResponses(r *dkg.ResponseBundle) []byte { return encode(r) }

func decodeResponses(b []byte) (*dkg.ResponseBundle, error) {
	r := new(dkg.ResponseBundle)
	return r, json.Unmarshal(b, r)
}

func encodeJustifications(j *dkg.JustificationBundle) []byte {
	if j == nil {
		return []byte("null")
	}
	out := justificationsJSON{From: j.DealerIndex, Session: j.SessionID, Signature: j.Signature}
	for _, x := range j.Justifications {
		out.Justifications = append(out.Justifications, justificationJSON{To: x.ShareIndex, Share: text(x.Share)})
	}
	return encode(out)
}

func decodeJustifications(b []byte) (*dkg.JustificationBundle, error) {
	var in *justificationsJSON
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, errors.New("nothing to justify")
	}
	j := &dkg.JustificationBundle{DealerIndex: in.From, SessionID: in.Session, Signature: in.Signature}
	for _, x := range in.Justifications {
		s, err := decodeScalar(x.Share)
		if err != nil {
			return nil, err
		}
		j.Justifications = append(j.Justifications, dkg.Justification{ShareIndex: x.To, Share: s})
	}
	return j, nil
}
