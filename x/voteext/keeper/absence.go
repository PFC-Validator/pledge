package keeper

import (
	"bytes"
	"errors"
	"slices"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/voteext/types"
)

// Unseen returns the power of the missing validators whose votes this block may
// hide, and remembers which votes its proposer did not show.
//
// A block does not say why a vote is missing. But less than a third of the power
// hides votes. So a validator is absent once proposers with more than a third
// did not show its vote, each in its latest block, because one of them is
// honest. Counting latest blocks, and not blocks in a row, a validator cannot
// start this again by showing itself once.
func (k *Keeper) Unseen(ctx sdk.Context, proposer []byte, validators []types.Validator, missing []bool) (int64, error) {
	var order []int
	for i, v := range validators {
		if v.Power > 0 {
			order = append(order, i)
		}
	}
	// Places by address stay the same when only powers change.
	slices.SortFunc(order, func(a, b int) int { return bytes.Compare(validators[a].Address, validators[b].Address) })
	members := make([][]byte, len(order))
	word := make([]byte, (len(order)+7)/8)
	power, total, some := map[string]int64{}, int64(0), false
	for place, i := range order {
		v := validators[i]
		members[place], power[string(v.Address)] = v.Address, v.Power
		total += v.Power
		if missing[i] {
			some = true
			mark(word, place)
		}
	}
	if err := k.keepMembers(ctx, members); err != nil {
		return 0, err
	}
	if _, ok := power[string(proposer)]; ok {
		if err := k.setMissing(ctx, proposer, word); err != nil {
			return 0, err
		}
	}
	if !some {
		return 0, nil
	}
	words, err := k.words(ctx)
	if err != nil {
		return 0, err
	}
	unseen := int64(0)
	for place, i := range order {
		if !missing[i] {
			continue
		}
		said := int64(0)
		for _, w := range words {
			if marked(w.Value, place) {
				said += power[string(w.Key)]
			}
		}
		if said*3 <= total {
			unseen += validators[i].Power
		}
	}
	return unseen, nil
}

// keepMembers moves what is remembered to the places of a new validator set. A
// validator that joins counts as seen, and one that left has no word.
func (k *Keeper) keepMembers(ctx sdk.Context, members [][]byte) error {
	stored, err := k.Members.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	joined := bytes.Join(members, nil)
	if bytes.Equal(stored, joined) {
		return nil
	}
	places := map[string]int{}
	for place, address := range members {
		places[string(address)] = place
	}
	words, err := k.words(ctx)
	if err != nil {
		return err
	}
	old := slices.Collect(slices.Chunk(stored, addressBytes))
	for _, w := range words {
		moved := make([]byte, (len(members)+7)/8)
		if _, ok := places[string(w.Key)]; ok {
			for place, address := range old {
				if to, ok := places[string(address)]; ok && marked(w.Value, place) {
					mark(moved, to)
				}
			}
		}
		if err := k.setMissing(ctx, w.Key, moved); err != nil {
			return err
		}
	}
	return k.Members.Set(ctx, joined)
}

// setMissing writes only what changes. Nothing missing needs no entry.
func (k *Keeper) setMissing(ctx sdk.Context, proposer, word []byte) error {
	stored, err := k.Missing.Get(ctx, proposer)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if none := !slices.ContainsFunc(word, func(b byte) bool { return b != 0 }); none {
		if err != nil {
			return nil
		}
		return k.Missing.Remove(ctx, proposer)
	}
	if bytes.Equal(stored, word) {
		return nil
	}
	return k.Missing.Set(ctx, proposer, word)
}

func (k *Keeper) words(ctx sdk.Context) ([]collections.KeyValue[[]byte, []byte], error) {
	it, err := k.Missing.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.KeyValues()
}

func mark(word []byte, place int) { word[place/8] |= 1 << (place % 8) }

func marked(word []byte, place int) bool { return word[place/8]&(1<<(place%8)) != 0 }
