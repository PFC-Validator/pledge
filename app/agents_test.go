package app_test

import (
	"testing"
	"time"

	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app/ante/blacklist"
	"github.com/terra-money/core/v2/app/recoverylock"
	"github.com/terra-money/core/v2/app/recoverylock/core"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// delegated is a desk on which the agent has an open instruction for R1.
func delegated(t *testing.T) (a *agentDesk, mandate string, open *intents.MsgFill) {
	a = &agentDesk{desk: newDesk(t, deskChain)}
	a.keys["agent"] = secp256k1.GenPrivKeyFromSecret([]byte("desk agent"))
	a.keys["sponsor"] = secp256k1.GenPrivKeyFromSecret([]byte("desk sponsor"))
	a.open()
	mandate = a.grant("one", "supplier")
	var res agents.MsgSubmitDelegatedResponse
	a.do(a.delegatedDoc(mandate, "R1"), &res)
	return a, mandate, &intents.MsgFill{Executor: a.address("relay"), IntentId: res.IntentId, FillId: "advance", Quantity: math.NewInt(95)}
}

// delegatedDoc has the delegate's own signature and another sender.
func (a *agentDesk) delegatedDoc(mandate, name string) *agents.MsgSubmitDelegated {
	a.t.Helper()
	doc := a.docFor(mandate, name, a.approve(name))
	body, err := agents.DelegatedIntent{MandateId: mandate, Doc: doc}.SigningBytes()
	require.NoError(a.t, err)
	signature, err := a.keys["agent"].Sign(body)
	require.NoError(a.t, err)
	return &agents.MsgSubmitDelegated{Submitter: a.address("relay"), MandateId: mandate, Doc: doc,
		PublicKey: a.keys["agent"].PubKey().Bytes(), Signature: signature}
}

// The ante handler sees the sender, not the delegate who signed. A locked or
// blacklisted delegate must still not be able to pay.
func TestAgentRestrictions(t *testing.T) {
	for name, tc := range map[string]struct {
		restrict func(*agentDesk)
		reason   error
	}{
		"recovery lock": {func(a *agentDesk) {
			cfg, err := core.NewConfig([][]byte{a.addr("agent")}, a.addr("buyer"), [][]byte{a.addr("servicer")}, 1, a.now.Add(time.Hour).Unix())
			require.NoError(a.t, err)
			a.Keepers.RecoveryLock.Cfg, a.Keepers.RecoveryLock.ChainID = cfg, a.chainID
		}, recoverylock.ErrLocked},
		"blacklist": {func(a *agentDesk) {
			blacklist.Blacklist[a.address("agent")] = true
			a.t.Cleanup(func() { delete(blacklist.Blacklist, a.address("agent")) })
		}, pledgeway.ErrUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			a, mandate, open := delegated(t)
			fresh := a.delegatedDoc(mandate, "R2")
			tc.restrict(a)
			require.ErrorIs(t, a.try(fresh, nil), tc.reason)
			require.ErrorIs(t, a.try(open, nil), tc.reason)
			require.EqualValues(t, 1_000, a.balance("supplier"))
			a.Keepers.RecoveryLock.ChainID = ""
			delete(blacklist.Blacklist, a.address("agent"))
			require.NoError(t, a.try(open, nil))
			require.EqualValues(t, 1_095, a.balance("supplier"))
		})
	}
}

// A chain that restarts from an export keeps the mandate, what it has set
// aside and its revocation.
func TestAgentStateSurvivesAnExport(t *testing.T) {
	a, mandate, open := delegated(t)
	revoked := a.grant("two", "supplier")
	a.do(&agents.MsgRevokeMandate{Signer: a.address("funder"), MandateId: revoked}, nil)
	fresh := a.delegatedDoc(revoked, "R2")
	a.next()
	exported, err := a.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	next := &agentDesk{desk: &desk{TerraApp: openDeskApp(t, deskChain), t: t, chainID: deskChain, now: a.now, keys: a.keys}}
	_, err = next.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: a.now, InitialHeight: exported.Height,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
	next.block(exported.Height)
	require.Equal(t, a.native(mandate), next.native(mandate))
	require.ErrorIs(t, next.try(fresh, nil), pledgeway.ErrUnauthorized)
	require.NoError(t, next.try(open, nil))
	require.EqualValues(t, 1_095, next.balance("supplier"))
	require.Equal(t, "105", next.native(mandate).Allowances[0].Remaining.String())
}
