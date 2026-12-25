package types

import (
	"bytes"

	intents "github.com/terra-money/core/v2/x/intents/types"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// maxRound bounds a round's number, so that no height computed from it can
// overflow.
const maxRound = 1 << 40

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

type roundID struct {
	market string
	number uint64
}

// contents is what the records of a round add up to.
type contents struct {
	round                         Round
	commitments                   map[uint64]Commitment
	reveals                       uint64
	waiting, dropped, buys, sells uint64
}

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	venues := make(map[string]Venue, len(g.Venues))
	for _, v := range g.Venues {
		if err := v.Validate(Ceilings()); err != nil {
			return err
		}
		if _, ok := venues[v.Market]; ok {
			return invalid("venue %s appears twice", v.Market)
		}
		venues[v.Market] = v
	}
	rounds := make(map[roundID]*contents, len(g.Rounds))
	for _, r := range g.Rounds {
		id := roundID{r.Market, r.Number}
		if _, ok := rounds[id]; ok {
			return invalid("round %d of %s appears twice", r.Number, r.Market)
		}
		if v, ok := venues[r.Market]; !ok || v.StartHeight == 0 {
			return invalid("round %d belongs to no active venue", r.Number)
		}
		if err := r.validate(); err != nil {
			return err
		}
		rounds[id] = &contents{round: r, commitments: map[uint64]Commitment{}}
	}
	for _, c := range g.Commitments {
		r, ok := rounds[roundID{c.Market, c.Round}]
		if !ok || c.Sequence <= r.round.Removed || c.Sequence > r.round.Commitments {
			return invalid("commitment %d belongs to no round", c.Sequence)
		}
		if _, ok := r.commitments[c.Sequence]; ok {
			return invalid("commitment %d of round %d of %s appears twice", c.Sequence, c.Round, c.Market)
		}
		if _, err := pledgeway.Address("committer", c.Committer); err != nil {
			return err
		}
		if err := CheckHash(c.Hash); err != nil {
			return err
		}
		if c.Height < 0 {
			return invalid("commitment %d has an impossible height", c.Sequence)
		}
		r.commitments[c.Sequence] = c
	}
	revealed := make(map[string]bool, len(g.Reveals))
	for _, v := range g.Reveals {
		r, ok := rounds[roundID{v.Market, v.Round}]
		if !ok {
			return invalid("reveal %s belongs to no round", v.IntentId)
		}
		if _, ok := r.commitments[v.Sequence]; !ok {
			return invalid("reveal %s has no commitment", v.IntentId)
		}
		if err := v.validate(); err != nil {
			return err
		}
		if revealed[v.IntentId] {
			return invalid("intent %s is revealed twice", v.IntentId)
		}
		revealed[v.IntentId] = true
		r.count(v)
	}
	for _, r := range g.Rounds {
		if err := rounds[roundID{r.Market, r.Number}].check(); err != nil {
			return err
		}
	}
	return nil
}

func (r Round) validate() error {
	switch {
	case r.Number == 0 || r.Number > maxRound || r.Commitments == 0 || r.Removed > r.Commitments || CheckHash(r.SetDigest) != nil,
		r.Reveals > r.Commitments || r.LoadedHeight < 0 || r.LoadedHeight == 0 && (r.Price > 0 || r.Search != nil || r.LastSequence > 0),
		r.LoadedHeight > 0 && r.LoadedBuys+r.LoadedSells > 0 && r.LastSequence == 0,
		r.Price > marketexecution.MaxPrice || r.Price > 0 && r.Search != nil || r.Price == 0 && r.Batches > 0 || r.Batches == 0 && r.Batch > 0 || r.Batches > r.Batch && r.Batch > 0,
		uint64(r.LoadedBuys)+uint64(r.LoadedSells)+r.Dropped > r.Reveals:
		return invalid("round %d of %s is not in a possible state", r.Number, r.Market)
	}
	if r.Search != nil {
		return r.Search.Validate()
	}
	return nil
}

func (v Reveal) validate() error {
	_, id, err := v.Doc.SigningBytes()
	if err != nil {
		return err
	}
	order, err := marketexecution.DecodeOrder(v.Doc)
	if err != nil {
		return err
	}
	if id != v.IntentId || order.Market != v.Market || int32(order.Side) != v.Side || (marketexecution.Order{Terms: order}).Rank() != v.Rank ||
		v.State < RevealState_REVEAL_STATE_WAITING || v.State > RevealState_REVEAL_STATE_CLOSED ||
		(v.State == RevealState_REVEAL_STATE_DROPPED) != (v.Reason != "") || v.Height < 0 {
		return invalid("reveal %s is not in a possible state", v.IntentId)
	}
	return nil
}

func (c *contents) count(v Reveal) {
	c.reveals++
	switch {
	case v.State == RevealState_REVEAL_STATE_WAITING:
		c.waiting++
	case v.State == RevealState_REVEAL_STATE_DROPPED:
		c.dropped++
	case v.Side == int32(marketexecution.Side_SIDE_BUY):
		c.buys++
	default:
		c.sells++
	}
}

// check compares a round's counters with its records. A round that is being
// removed has only some of them left.
func (c *contents) check() error {
	r := c.round
	if uint64(len(c.commitments)) != r.Commitments-r.Removed {
		return invalid("round %d of %s lacks commitments", r.Number, r.Market)
	}
	if r.Removed > 0 {
		return nil
	}
	if c.reveals != r.Reveals || c.dropped != r.Dropped || c.buys != uint64(r.LoadedBuys) || c.sells != uint64(r.LoadedSells) {
		return invalid("round %d of %s does not match its reveals", r.Number, r.Market)
	}
	return nil
}

// CheckDigests works every set digest out again. It needs the chain ID, which
// an exported state does not carry.
func (g GenesisState) CheckDigests(chainID string) error {
	rebuilt := make(map[roundID]*Round, len(g.Rounds))
	for _, r := range g.Rounds {
		rebuilt[roundID{r.Market, r.Number}] = &Round{}
	}
	for _, c := range g.Commitments {
		r := rebuilt[roundID{c.Market, c.Round}]
		// Exported commitments are in order. Another order gives another digest.
		if err := r.Extend(chainID, c); err != nil {
			return err
		}
	}
	for _, r := range g.Rounds {
		if r.Removed == 0 && !bytes.Equal(rebuilt[roundID{r.Market, r.Number}].SetDigest, r.SetDigest) {
			return ErrDigest(r)
		}
	}
	return nil
}

// Sealed is the order that a reveal opens.
func (m MsgReveal) Sealed(chainID string) (SealedOrder, error) {
	order, err := m.Doc.Marshal()
	return SealedOrder{ChainId: chainID, Market: m.Market, Round: m.Round, Committer: m.Committer, Salt: m.Salt, Order: order}, err
}

// Seal returns the message that commits to a signed order. The caller keeps
// the order, the signature and the salt until the reveal phase.
func Seal(doc intents.IntentDoc, committer, market string, round uint64, salt []byte) (*MsgCommit, error) {
	reveal := MsgReveal{Market: market, Round: round, Committer: committer, Salt: salt, Doc: doc}
	sealed, err := reveal.Sealed(doc.ChainId)
	if err != nil {
		return nil, err
	}
	hash, err := sealed.Hash()
	return &MsgCommit{Committer: committer, Market: market, Round: round, Hash: hash}, err
}
