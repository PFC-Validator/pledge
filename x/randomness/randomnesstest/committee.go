// Package randomnesstest makes committees for tests. One dealer knows the
// whole secret, so its keys are marked simulated and are good for nothing else.
package randomnesstest

import (
	"encoding/hex"

	"github.com/drand/kyber/share"
	"github.com/drand/kyber/util/random"
	"github.com/drand/kyber/xof/blake2xb"

	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
)

// Committee returns the epoch and the key files of its validators, given as
// consensus addresses. The same name always gives the same key.
func Committee(name, chainID string, epoch types.Epoch, threshold int, validators ...string) (types.Epoch, []beacon.KeyFile) {
	group := beacon.KeyGroup()
	poly := share.NewPriPoly(group, threshold, nil, random.New(blake2xb.New([]byte(name))))
	_, commits := poly.Commit(nil).Info()
	epoch.Key = types.GroupKey{Ciphersuite: beacon.Ciphersuite, Threshold: uint32(threshold), Simulated: true}
	for _, c := range commits {
		epoch.Key.Commitments = append(epoch.Key.Commitments, must(c.MarshalBinary()))
	}
	id := epoch.Key.ID()
	files := make([]beacon.KeyFile, len(validators))
	epoch.Participants = nil
	for i, v := range validators {
		index := uint32(i)
		secret := must(poly.Eval(i).V.MarshalBinary())
		files[i] = beacon.KeyFile{ChainID: chainID, Epoch: epoch.Number, KeyID: hex.EncodeToString(id), Index: index, Secret: hex.EncodeToString(secret)}
		message := types.KeyConfirmation{ChainId: chainID, Epoch: epoch.Number, KeyId: id, Index: index, Validator: v}.SignBytes()
		epoch.Participants = append(epoch.Participants, types.Participant{Index: index, Validator: v, Confirmation: must(beacon.Sign(secret, message))})
	}
	return must(epoch.Assign(chainID)), files
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
