// Package ceremony makes an epoch's threshold key without anyone ever holding
// the whole secret. It runs the distributed key generation of
// github.com/drand/kyber v1.3.2 (share/dkg) over a board that every
// contributor can read and write.
//
// The protocol assumes that all contributors see the same messages when a
// phase ends. When they do not, their keys differ. Every contributor therefore
// signs the result with its new share, and the ceremony succeeds only if a
// threshold of them, which is more than half, signed the same one.
package ceremony

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/drand/kyber"
	"github.com/drand/kyber/share/dkg"
	"github.com/drand/kyber/sign/schnorr"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
)

// Phases of a ceremony. Each contributor posts once in each.
const (
	phaseDeal     = "1-deal"
	phaseResponse = "2-response"
	phaseJustify  = "3-justify"
	phaseConfirm  = "4-confirm"
)

const pollInterval = 50 * time.Millisecond

// suite has the group of the epoch's public keys. The contributors' own keys
// are in the same group.
var suite = beacon.KeyGroup().(dkg.Suite)

// Member is one contributor. It holds share Index for Validator.
type Member struct {
	Index     uint32 `json:"index"`
	Validator string `json:"validator"`
	PublicKey string `json:"public_key"`
}

// Group is what the contributors agree on beforehand. Every message is bound
// to all of it.
type Group struct {
	ChainID          string   `json:"chain_id"`
	Epoch            uint64   `json:"epoch"`
	ActivationHeight int64    `json:"activation_height"`
	RoundInterval    uint32   `json:"round_interval"`
	Threshold        uint32   `json:"threshold"`
	Simulated        bool     `json:"simulated"`
	Session          string   `json:"session"`
	Members          []Member `json:"members"`
}

// NewSession returns a random session ID. Every attempt needs its own.
func NewSession() string { return hex.EncodeToString(dkg.GetNonce()) }

// NewContributor returns a contributor's long-term secret and public key.
func NewContributor() (secret, public string, err error) {
	s := suite.Scalar().Pick(suite.RandomStream())
	b, err := s.MarshalBinary()
	if err != nil {
		return "", "", err
	}
	p, err := suite.Point().Mul(s, nil).MarshalBinary()
	return hex.EncodeToString(b), hex.EncodeToString(p), err
}

// Validate checks the definition of a group. It cannot tell whether the
// validators exist.
func (g Group) Validate() error {
	_, err := g.nodes()
	return err
}

func (g Group) nodes() ([]dkg.Node, error) {
	if g.ChainID == "" || g.Epoch == 0 || g.ActivationHeight <= 0 || g.RoundInterval == 0 {
		return nil, errors.New("the group needs a chain ID, an epoch, an activation height and a round interval")
	}
	if b, err := hex.DecodeString(g.Session); err != nil || len(b) != dkg.NonceLength {
		return nil, fmt.Errorf("the session must be %d random bytes in hex", dkg.NonceLength)
	}
	n := len(g.Members)
	if n > types.MaxParticipants || int(g.Threshold) > n || 2*int(g.Threshold) <= n || g.Threshold < 2 {
		return nil, fmt.Errorf("a threshold of %d does not suit %d members: it must be more than half of at most %d", g.Threshold, n, types.MaxParticipants)
	}
	nodes := make([]dkg.Node, n)
	for i, m := range g.Members {
		if _, err := sdk.ConsAddressFromBech32(m.Validator); err != nil {
			return nil, fmt.Errorf("the validator of member %d: %w", m.Index, err)
		}
		if slices.ContainsFunc(g.Members[:i], func(o Member) bool { return o.Validator == m.Validator }) {
			return nil, fmt.Errorf("member %d has the validator of another", m.Index)
		}
		if m.Index >= types.MaxParticipants || i > 0 && m.Index <= g.Members[i-1].Index {
			return nil, errors.New("the members' indices must be ascending")
		}
		p, err := decodePoint(m.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("the public key of member %d: %w", m.Index, err)
		}
		if slices.ContainsFunc(nodes[:i], func(o dkg.Node) bool { return o.Public.Equal(p) }) {
			return nil, fmt.Errorf("member %d has the public key of another", m.Index)
		}
		nodes[i] = dkg.Node{Index: m.Index, Public: p}
	}
	return nodes, nil
}

// Board is where the contributors exchange messages. Read returns what each
// index posted in a phase. A second post of an index in a phase must fail.
type Board interface {
	Post(phase string, index uint32, message []byte) error
	Read(phase string) (map[uint32][]byte, error)
}

type confirmation struct {
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"`
}

// Run takes one contributor through the ceremony. A phase ends when everyone
// has posted, or after wait. save is called with the secret share before the
// share is confirmed, so that no confirmed share can be lost.
//
// The epoch lists the members whose confirmation arrived in time. Two honest
// contributors can disagree about a late one, but not about the key.
func Run(ctx context.Context, g Group, secret string, board Board, wait time.Duration, save func(beacon.KeyFile) error) (types.Epoch, error) {
	c, err := newContributor(g, secret, board, wait)
	if err != nil {
		return types.Epoch{}, err
	}
	result, err := c.generate(ctx)
	if err != nil {
		return types.Epoch{}, err
	}
	return c.confirm(ctx, result, save)
}

type contributor struct {
	group  Group
	self   Member
	config *dkg.Config
	dkg    *dkg.DistKeyGenerator
	board  Board
	wait   time.Duration
}

func newContributor(g Group, secret string, board Board, wait time.Duration) (*contributor, error) {
	nodes, err := g.nodes()
	if err != nil {
		return nil, err
	}
	long, err := decodeScalar(secret)
	if err != nil {
		return nil, errors.New("the contributor's secret key is not valid")
	}
	// Every signed message carries the hash of the whole group.
	b, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}
	c := &contributor{group: g, board: board, wait: wait, config: &dkg.Config{
		Suite: suite, Longterm: long, NewNodes: nodes, Threshold: int(g.Threshold),
		FastSync: true, Nonce: pledgeway.Hash(b), Auth: schnorr.NewScheme(suite),
	}}
	public := suite.Point().Mul(long, nil)
	i := slices.IndexFunc(nodes, func(n dkg.Node) bool { return n.Public.Equal(public) })
	if i < 0 {
		return nil, errors.New("the contributor is not a member of the group")
	}
	c.self = g.Members[i]
	c.dkg, err = dkg.NewDistKeyHandler(c.config)
	return c, err
}

// await returns a phase's messages once it has ended.
func (c *contributor) await(ctx context.Context, phase string) (map[uint32][]byte, error) {
	deadline := time.Now().Add(c.wait)
	for {
		posted, err := c.board.Read(phase)
		if err != nil {
			return nil, err
		}
		if len(posted) >= len(c.group.Members) || !time.Now().Before(deadline) {
			return posted, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// exchange posts this contributor's message and returns everyone's valid ones.
// A message that does not decode or is not signed by its author is as good as
// missing. So is a copy of another's message, which the library would hold
// against its author.
func exchange[P dkg.Packet](ctx context.Context, c *contributor, phase string, mine []byte, decode func([]byte) (P, error)) ([]P, error) {
	if err := c.board.Post(phase, c.self.Index, mine); err != nil {
		return nil, err
	}
	posted, err := c.await(ctx, phase)
	if err != nil {
		return nil, err
	}
	var out []P
	for _, m := range c.group.Members {
		p, err := decode(posted[m.Index])
		if err == nil && p.Index() == m.Index && dkg.VerifyPacketSignature(c.config, p) == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

func (c *contributor) generate(ctx context.Context) (*dkg.Result, error) {
	deal, err := c.dkg.Deals()
	if err != nil {
		return nil, err
	}
	deals, err := exchange(ctx, c, phaseDeal, encodeDeals(deal), decodeDeals)
	if err != nil {
		return nil, err
	}
	response, err := c.dkg.ProcessDeals(deals)
	if err != nil {
		return nil, err
	}
	responses, err := exchange(ctx, c, phaseResponse, encodeResponses(response), decodeResponses)
	if err != nil {
		return nil, err
	}
	result, justification, err := c.dkg.ProcessResponses(responses)
	if err != nil || result != nil {
		return result, err
	}
	// Contributors with nothing to justify post too, so that nobody waits.
	justifications, err := exchange(ctx, c, phaseJustify, encodeJustifications(justification), decodeJustifications)
	if err != nil {
		return nil, err
	}
	return c.dkg.ProcessJustifications(justifications)
}

func (c *contributor) confirm(ctx context.Context, result *dkg.Result, save func(beacon.KeyFile) error) (types.Epoch, error) {
	g := c.group
	epoch := types.Epoch{
		Number: g.Epoch, ActivationHeight: g.ActivationHeight, RoundInterval: g.RoundInterval,
		Key: types.GroupKey{Ciphersuite: beacon.Ciphersuite, Threshold: g.Threshold, Simulated: g.Simulated},
	}
	for _, p := range result.Key.Commits {
		b, err := p.MarshalBinary()
		if err != nil {
			return epoch, err
		}
		epoch.Key.Commitments = append(epoch.Key.Commitments, b)
	}
	id := epoch.Key.ID()
	share, err := result.Key.Share.V.MarshalBinary()
	if err != nil {
		return epoch, err
	}
	file := beacon.KeyFile{ChainID: g.ChainID, Epoch: g.Epoch, KeyID: hex.EncodeToString(id), Index: c.self.Index, Secret: hex.EncodeToString(share)}
	if err := save(file); err != nil {
		return epoch, err
	}
	message := func(m Member) []byte {
		return types.KeyConfirmation{ChainId: g.ChainID, Epoch: g.Epoch, KeyId: id, Index: m.Index, Validator: m.Validator}.SignBytes()
	}
	signature, err := beacon.Sign(share, message(c.self))
	if err != nil {
		return epoch, err
	}
	b, err := json.Marshal(confirmation{KeyID: file.KeyID, Signature: hex.EncodeToString(signature)})
	if err != nil {
		return epoch, err
	}
	if err := c.board.Post(phaseConfirm, c.self.Index, b); err != nil {
		return epoch, err
	}
	posted, err := c.await(ctx, phaseConfirm)
	if err != nil {
		return epoch, err
	}
	for _, m := range g.Members {
		var said confirmation
		if !slices.ContainsFunc(result.QUAL, func(n dkg.Node) bool { return n.Index == m.Index }) ||
			json.Unmarshal(posted[m.Index], &said) != nil || said.KeyID != file.KeyID {
			continue
		}
		signature, err := hex.DecodeString(said.Signature)
		if err != nil {
			continue
		}
		public, err := beacon.PublicShares(epoch.Key.Commitments, []uint32{m.Index})
		if err != nil {
			return epoch, err
		}
		if beacon.Verify(public[0], message(m), signature) == nil {
			epoch.Participants = append(epoch.Participants, types.Participant{Index: m.Index, Validator: m.Validator, Confirmation: signature})
		}
	}
	if len(epoch.Participants) < int(g.Threshold) {
		return epoch, fmt.Errorf("only %d of %d members confirmed key %s, and %d are needed: start again with a new session",
			len(epoch.Participants), len(g.Members), file.KeyID, g.Threshold)
	}
	return epoch.Assign(g.ChainID)
}

func decodePoint(s string) (kyber.Point, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, err
	}
	p := suite.Point()
	return p, p.UnmarshalBinary(b)
}

func decodeScalar(s string) (kyber.Scalar, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, err
	}
	v := suite.Scalar()
	return v, v.UnmarshalBinary(b)
}
