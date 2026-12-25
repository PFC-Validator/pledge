package app_test

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/ante/blacklist"
	"github.com/terra-money/core/v2/app/keepers"
	"github.com/terra-money/core/v2/app/recoverylock"
	"github.com/terra-money/core/v2/app/recoverylock/core"
	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	deskChain  = "Pledgeway-9"
	dollar     = "utestusd"
	deskVault  = "desk/vault"
	deskTopic  = "desk/funding"
	fundSchema = "FundPayload"
)

var deskStart = time.Unix(1_800_000_000, 0).UTC()

// desk is a chain on which a funder advances invoices.
type desk struct {
	*app.TerraApp
	t       *testing.T
	chainID string
	now     time.Time
	keys    map[string]*secp256k1.PrivKey
	// votes are in the commit of every block, if a test wants any.
	votes func() []abci.VoteInfo
}

func (d *desk) commit() abci.CommitInfo {
	if d.votes == nil {
		return abci.CommitInfo{}
	}
	return abci.CommitInfo{Votes: d.votes()}
}

func deskKeys() map[string]*secp256k1.PrivKey {
	keys := map[string]*secp256k1.PrivKey{}
	for _, name := range []string{"funder", "supplier", "servicer", "buyer", "relay"} {
		keys[name] = secp256k1.GenPrivKeyFromSecret([]byte("desk " + name))
	}
	return keys
}

func openDeskApp(t *testing.T, chainID string) *app.TerraApp {
	t.Helper()
	chain := app.NewTerraApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, nil, setupSimulationHome(t, t.TempDir()), 0,
		app.MakeEncodingConfig(), simtestutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(chainID))
	t.Cleanup(func() { require.NoError(t, chain.Close()) })
	return chain
}

func newDesk(t *testing.T, chainID string) *desk {
	d := &desk{TerraApp: openDeskApp(t, chainID), t: t, chainID: chainID, now: deskStart, keys: deskKeys()}
	cfg := simtestutil.DefaultStartUpConfig()
	validators, err := cfg.ValidatorSet()
	require.NoError(t, err)
	accounts := []authtypes.GenesisAccount{cfg.GenesisAccounts[0].GenesisAccount}
	balances := []banktypes.Balance{{Address: accounts[0].GetAddress().String(), Coins: cfg.GenesisAccounts[0].Coins}}
	for _, name := range []string{"funder", "supplier", "servicer", "buyer", "relay"} {
		accounts = append(accounts, authtypes.NewBaseAccount(d.addr(name), d.keys[name].PubKey(), 0, 0))
		balances = append(balances, banktypes.Balance{Address: d.address(name), Coins: sdk.NewCoins(sdk.NewInt64Coin(dollar, 1_000))})
	}
	genesis, err := simtestutil.GenesisStateWithValSet(d.GetAppCodec(), d.DefaultGenesis(), validators, accounts, balances...)
	require.NoError(t, err)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	_, err = d.InitChain(&abci.RequestInitChain{ChainId: chainID, Time: d.now, InitialHeight: 1,
		ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state})
	require.NoError(t, err)
	d.block(1)
	return d
}

func (d *desk) addr(name string) sdk.AccAddress {
	return sdk.AccAddress(d.keys[name].PubKey().Address())
}
func (d *desk) address(name string) string { return d.addr(name).String() }

func (d *desk) block(height int64) {
	d.t.Helper()
	d.now = d.now.Add(time.Second)
	_, err := d.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height, Time: d.now, DecidedLastCommit: d.commit()})
	require.NoError(d.t, err)
	_, err = d.Commit()
	require.NoError(d.t, err)
}

func (d *desk) next() { d.block(d.LastBlockHeight() + 1) }

func (d *desk) ctx() sdk.Context {
	return d.NewUncachedContext(false, tmproto.Header{ChainID: d.chainID, Height: d.LastBlockHeight() + 1, Time: d.now})
}

// try runs a message the way a transaction does after its signatures were
// checked. The next block commits it.
func (d *desk) try(msg sdk.Msg, into proto.Message) error {
	d.t.Helper()
	ctx, write := d.ctx().CacheContext()
	res, err := d.MsgServiceRouter().Handler(msg)(ctx, msg)
	if err != nil {
		return err
	}
	write()
	if into != nil {
		require.Len(d.t, res.MsgResponses, 1)
		require.NoError(d.t, proto.Unmarshal(res.MsgResponses[0].Value, into))
	}
	return nil
}

func (d *desk) do(msg sdk.Msg, into proto.Message) {
	d.t.Helper()
	require.NoError(d.t, d.try(msg, into), sdk.MsgTypeURL(msg))
}

func (d *desk) balance(name string) int64 {
	return d.Keepers.BankKeeper.GetBalance(d.ctx(), d.addr(name), dollar).Amount.Int64()
}

func (d *desk) attest(account string, s attestation.Statement, claims pledgeway.Marshaler) string {
	d.t.Helper()
	var err error
	s.Claims, err = claims.Marshal()
	require.NoError(d.t, err)
	s.ChainId, s.Issuer, s.KeyId, s.Audience, s.IssuedUnixTime = d.chainID, "desk/"+account, "k1", "desk", d.now.Unix()
	if !s.Expires.IsSet() {
		s.Expires = pledgeway.Deadline{UnixTime: d.now.Add(24 * time.Hour).Unix()}
	}
	body, err := pledgeway.SigningBytes(pledgeway.StatementDomain, &s)
	require.NoError(d.t, err)
	signature, err := d.keys[account].Sign(body)
	require.NoError(d.t, err)
	var res attestation.MsgSubmitAttestationResponse
	d.do(&attestation.MsgSubmitAttestation{Submitter: d.address("relay"), Statement: s, Signature: signature}, &res)
	return res.Id
}

// open sets the desk up.
func (d *desk) open() {
	d.t.Helper()
	funder := d.address("funder")
	d.do(&policy.MsgCreateNamespace{Owner: funder, Name: "desk"}, nil)
	for _, account := range []string{"buyer", "servicer"} {
		d.do(&attestation.MsgRegisterIssuer{Signer: funder,
			Issuer: attestation.Issuer{Id: "desk/" + account, Admin: d.address(account), Schemas: []string{obligations.SchemaBuyerApproval, obligations.SchemaClearedReceipt}, Subjects: []string{"desk/*"}},
			Key:    attestation.IssuerKey{KeyId: "k1", Type: attestation.KeyType_KEY_TYPE_SECP256K1, PublicKey: d.keys[account].PubKey().Bytes()},
		}, nil)
	}
	d.do(&collateral.MsgCreateVault{Owner: funder, Id: deskVault, Handlers: []string{expected.HandlerFund, expected.HandlerGuarantee},
		Denoms: []string{dollar}, Backend: collateral.Backend_BACKEND_ESCROW}, nil)
	d.do(&policy.MsgSetRules{Signer: funder, Rules: policy.Rules{
		Scope: deskVault, Admin: funder, Guardian: d.address("relay"), Recovery: []string{d.address("servicer")}, RecoveryThreshold: 1, RelaxationDelayBlocks: 10,
		Grants: []policy.Grant{{Principal: funder, Denom: dollar, MaxAmount: math.NewInt(95),
			Actions: []string{expected.ActionConsume, expected.ActionReserve, expected.ActionWithdraw}}},
		Budgets: []policy.Budget{{Denom: dollar, Capacity: math.NewInt(300), RefillPerBlock: math.ZeroInt()}},
	}}, nil)
	d.do(&intents.MsgRegisterType{Publisher: funder, Name: "desk/fund", Version: 1, Schema: fundSchema,
		Handler: expected.HandlerFund, FillRule: intents.FillRule_FILL_RULE_EXACT}, nil)
	d.do(&topics.MsgCreateTopic{Owner: funder, Topic: topics.Topic{Id: deskTopic, Visibility: topics.Visibility_VISIBILITY_PUBLIC,
		Publishers: []string{d.address("relay")}, Executors: []string{d.address("relay")}, Handlers: []string{expected.HandlerIntentFill}}}, nil)
	d.do(&collateral.MsgDeposit{Depositor: funder, OperationId: "deposit", Vault: deskVault, Amount: sdk.NewInt64Coin(dollar, 285)}, nil)
}

// approve opens an invoice, attaches the buyer's approval and reserves its
// advance.
func (d *desk) approve(name string) (approval string) {
	d.t.Helper()
	funder, supplier := d.address("funder"), d.address("supplier")
	id := "desk/" + name
	face, advance := math.NewInt(100), math.NewInt(95)
	var opened obligations.MsgOpenObligationResponse
	d.do(&obligations.MsgOpenObligation{Signer: supplier, Id: id, Terms: obligations.Terms{
		Supplier: supplier, Funder: funder, Servicer: d.address("servicer"), Resolver: d.address("relay"),
		BuyerIssuer: "desk/buyer", ServicerIssuer: "desk/servicer", Currency: "USD", Face: face, SettlementDenom: dollar, Advance: advance,
		DueUnixTime: d.now.Add(48 * time.Hour).Unix(), TermsHash: pledgeway.Hash([]byte(name)), WaterfallVersion: 1,
		Waterfall: []obligations.Tier{{Recipient: funder, Fixed: math.ZeroInt(), Label: "funder"}}, SameUnit: true,
	}}, &opened)
	approval = d.attest("buyer", attestation.Statement{Schema: obligations.SchemaBuyerApproval, Subject: id, SourceRecordId: "approval-" + name},
		&obligations.BuyerApproval{Obligation: id, Commitment: opened.Commitment, Supplier: supplier, SettlementDenom: dollar, Face: face, Advance: advance})
	d.do(&obligations.MsgApprove{Signer: d.address("relay"), Obligation: id, AttestationId: approval}, nil)
	d.do(&collateral.MsgReserve{Signer: funder, Id: id + "-advance", Vault: deskVault, Amount: sdk.NewCoin(dollar, advance), Beneficiary: supplier,
		Purpose: id, Handler: expected.HandlerFund, Expires: pledgeway.Deadline{UnixTime: d.now.Add(24 * time.Hour).Unix()}}, nil)
	return approval
}

// instruct returns the funder's signed instruction to pay the advance.
func (d *desk) instruct(name, approval string) *intents.MsgSubmitIntent {
	d.t.Helper()
	payload, err := (&obligations.FundPayload{Obligation: "desk/" + name, Vault: deskVault, Reservation: "desk/" + name + "-advance",
		Supplier: d.address("supplier"), Denom: dollar, Amount: math.NewInt(95), Approval: approval}).Marshal()
	require.NoError(d.t, err)
	doc := intents.IntentDoc{ChainId: d.chainID, Type: "desk/fund", TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(fundSchema)),
		Principal: d.address("funder"), Nonce: name, Deadline: pledgeway.Deadline{UnixTime: d.now.Add(24 * time.Hour).Unix()},
		Denom: dollar, Quantity: math.NewInt(95), Payload: payload, Executors: []string{d.address("relay")}}
	body, err := pledgeway.SigningBytes(pledgeway.IntentDomain, &doc)
	require.NoError(d.t, err)
	signature, err := d.keys["funder"].Sign(body)
	require.NoError(d.t, err)
	return &intents.MsgSubmitIntent{Submitter: d.address("relay"), Doc: doc, PublicKey: d.keys["funder"].PubKey().Bytes(), Signature: signature}
}

// queue submits the instruction and queues its fill.
func (d *desk) queue(name, approval string) *topics.MsgExecute {
	d.t.Helper()
	var submitted intents.MsgSubmitIntentResponse
	d.do(d.instruct(name, approval), &submitted)
	body, err := (&intents.FillCommand{IntentId: submitted.IntentId, FillId: "advance", Quantity: math.NewInt(95)}).Marshal()
	require.NoError(d.t, err)
	d.do(&topics.MsgEnqueue{Publisher: d.address("relay"), Topic: deskTopic, CommandId: name,
		Handler: expected.HandlerIntentFill, HandlerVersion: 1, Body: body}, nil)
	return &topics.MsgExecute{Executor: d.address("relay"), Topic: deskTopic, CommandId: name}
}

func (d *desk) transfer(operation string, amount int64) string {
	d.t.Helper()
	var res obligations.MsgTransferResponse
	d.do(&obligations.MsgTransfer{Payer: d.address("servicer"), OperationId: operation, Beneficiary: d.address("funder"),
		Amount: sdk.NewInt64Coin(dollar, amount)}, &res)
	return res.TransferId
}

func (d *desk) remit(operation, transfer string, amount int64) *obligations.MsgRecordRemittance {
	return &obligations.MsgRecordRemittance{Servicer: d.address("servicer"), OperationId: operation, TransferId: transfer,
		Allocations: []obligations.Allocation{{Obligation: "desk/R1", Amount: math.NewInt(amount), SettlementAmount: math.ZeroInt()}}}
}

func pledgewayState(t *testing.T, state json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var all map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &all))
	maps.DeleteFunc(all, func(name string, _ json.RawMessage) bool {
		for _, key := range keepers.PledgewayModules {
			if name == key {
				return false
			}
		}
		return true
	})
	require.Len(t, all, len(keepers.PledgewayModules))
	return all
}

// An export in the middle of the work must carry on where it stopped: nothing
// is paid twice and nothing that was due is lost.
func TestExportKeepsPledgewayState(t *testing.T) {
	for name, zeroHeight := range map[string]bool{"at height": false, "for zero height": true} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t, deskChain)
			d.open()
			d.next()

			// R1 is funded and partly repaid. R2 waits in the queue. R3 lost
			// its approval and has an open exception. One record has expired.
			first := d.queue("R1", d.approve("R1"))
			var original topics.MsgExecuteResponse
			d.do(first, &original)
			require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, original.Command.State, original.Command.Reason)
			second := d.queue("R2", d.approve("R2"))
			d.next()
			receipt := d.attest("servicer", attestation.Statement{Schema: obligations.SchemaClearedReceipt, Subject: "desk/R1", SourceRecordId: "credit-1"},
				&obligations.ClearedReceipt{Currency: "USD", Amount: math.NewInt(100)})
			d.do(&obligations.MsgRecordCollection{Servicer: d.address("servicer"), OperationId: "collect", AttestationId: receipt,
				Allocations: []obligations.Allocation{{Obligation: "desk/R1", Amount: math.NewInt(100), SettlementAmount: math.ZeroInt()}}}, nil)
			d.do(d.remit("book-1", d.transfer("pay-1", 60), 60), nil)
			unbooked := d.transfer("pay-2", 40)
			d.attest("servicer", attestation.Statement{Schema: obligations.SchemaClearedReceipt, Subject: "desk/note", SourceRecordId: "note",
				Expires: pledgeway.Deadline{UnixTime: d.now.Add(2 * time.Second).Unix()}}, &obligations.ClearedReceipt{Currency: "USD", Amount: math.OneInt()})
			d.do(&attestation.MsgRevoke{Signer: d.address("buyer"), AttestationId: d.approve("R3"), Reason: "wrong goods"}, nil)
			for range 4 {
				d.next()
			}
			require.EqualValues(t, 1_095, d.balance("supplier"))

			exported, err := d.ExportAppStateAndValidators(zeroHeight, nil, nil)
			require.NoError(t, err)
			require.Equal(t, d.LastBlockHeight()+1, exported.Height)
			var evidence attestation.GenesisState
			state := pledgewayState(t, exported.AppState)
			d.GetAppCodec().MustUnmarshalJSON(state[attestation.ModuleName], &evidence)
			require.NotEmpty(t, evidence.ExpiryMarks)

			next := &desk{TerraApp: openDeskApp(t, deskChain), t: t, chainID: deskChain, now: d.now, keys: d.keys}
			_, err = next.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: d.now, InitialHeight: exported.Height,
				ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
			require.NoError(t, err)
			next.block(exported.Height)
			again, err := next.ExportAppStateAndValidators(false, nil, nil)
			require.NoError(t, err)
			for module, want := range state {
				require.JSONEq(t, string(want), string(pledgewayState(t, again.AppState)[module]), module)
			}

			var replayed topics.MsgExecuteResponse
			next.do(first, &replayed)
			require.Equal(t, original, replayed)
			require.EqualValues(t, 1_095, next.balance("supplier"))
			next.do(second, &replayed)
			require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, replayed.Command.State, replayed.Command.Reason)
			require.EqualValues(t, 1_190, next.balance("supplier"))
			require.ErrorIs(t, next.try(next.remit("book-again", "pay-1", 40), nil), pledgeway.ErrNotFound)
			var booked obligations.MsgRecordRemittanceResponse
			next.do(next.remit("book-2", unbooked, 40), &booked)
			require.Equal(t, []string{"desk/R1"}, booked.Closed)
		})
	}
}

// A chain that never used the modules still restarts at zero.
func TestZeroHeightExportWithoutPledgewayState(t *testing.T) {
	d := newDesk(t, deskChain)
	exported, err := d.ExportAppStateAndValidators(true, nil, nil)
	require.NoError(t, err)
	require.Zero(t, exported.Height)
	next := openDeskApp(t, deskChain)
	_, err = next.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: d.now, InitialHeight: 1,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
}

// The test handler does nothing but count, and a live chain is no place for
// it. The chain ID alone decides, so that all nodes agree.
func TestCountingHandlerIsOnTestChainsOnly(t *testing.T) {
	for chainID, want := range map[string]bool{
		"Pledgeway-1": true, "Pledgeway-9": true, "local-test-1": true,
		"": false, "pisco-1": false, "Pledge-1": false, "columbus-5": false, "pledgeway": false,
	} {
		t.Run(chainID, func(t *testing.T) {
			d := &desk{TerraApp: openDeskApp(t, chainID), t: t, chainID: chainID, now: deskStart, keys: deskKeys()}
			ctx := d.ctx()
			require.NoError(t, d.Keepers.TopicsKeeper.InitGenesis(ctx, *topics.DefaultGenesis()))
			require.NoError(t, d.Keepers.PolicyKeeper.InitGenesis(ctx, *policy.DefaultGenesis()))
			d.do(&policy.MsgCreateNamespace{Owner: d.address("funder"), Name: "desk"}, nil)
			relay := d.address("relay")
			d.do(&topics.MsgCreateTopic{Owner: d.address("funder"), Topic: topics.Topic{Id: "desk/count", Visibility: topics.Visibility_VISIBILITY_PUBLIC,
				Publishers: []string{relay}, Executors: []string{relay}, Handlers: []string{expected.HandlerTest}}}, nil)
			body, err := (&topics.TestCommand{Key: "a", Outcome: "succeed"}).Marshal()
			require.NoError(t, err)
			err = d.try(&topics.MsgEnqueue{Publisher: relay, Topic: "desk/count", CommandId: "count",
				Handler: expected.HandlerTest, HandlerVersion: 1, Body: body}, nil)
			if want {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, pledgeway.ErrNotAllowed)
			}
		})
	}
}

// Money may reach the escrow account only through x/collateral, which writes
// down whose it is.
func TestEscrowAccount(t *testing.T) {
	d := newDesk(t, deskChain)
	escrow := d.Keepers.AccountKeeper.GetModuleAccount(d.ctx(), collateral.ModuleName)
	require.Empty(t, escrow.GetPermissions())
	require.True(t, d.Keepers.BankKeeper.BlockedAddr(escrow.GetAddress()))
	require.Error(t, d.try(&banktypes.MsgSend{FromAddress: d.address("funder"), ToAddress: escrow.GetAddress().String(),
		Amount: sdk.NewCoins(sdk.NewInt64Coin(dollar, 1))}, nil))
}

// The ante handler sees who relays an instruction, not who signed it. A
// locked or blacklisted principal must still not be able to pay, whether the
// instruction is new or was accepted before.
func TestPrincipalRestrictions(t *testing.T) {
	lock := func(d *desk) {
		cfg, err := core.NewConfig([][]byte{d.addr("funder")}, d.addr("buyer"), [][]byte{d.addr("servicer")}, 1, d.now.Add(time.Hour).Unix())
		require.NoError(d.t, err)
		d.Keepers.RecoveryLock.Cfg, d.Keepers.RecoveryLock.ChainID = cfg, d.chainID
	}
	list := func(d *desk) {
		blacklist.Blacklist[d.address("funder")] = true
		d.t.Cleanup(func() { delete(blacklist.Blacklist, d.address("funder")) })
	}
	for name, tc := range map[string]struct {
		restrict func(*desk)
		reason   error
	}{
		"recovery lock": {lock, recoverylock.ErrLocked},
		"blacklist":     {list, pledgeway.ErrUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t, deskChain)
			d.open()
			queued := d.queue("R1", d.approve("R1"))
			fresh := d.instruct("R2", d.approve("R2"))
			tc.restrict(d)

			require.ErrorIs(t, d.try(fresh, nil), tc.reason)
			var res topics.MsgExecuteResponse
			d.do(queued, &res)
			require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, res.Command.State)
			require.Contains(t, res.Command.LastAttempt.Reason, tc.reason.Error())
			require.EqualValues(t, 1_000, d.balance("supplier"))

			// The restriction ends and the instruction is still good.
			d.Keepers.RecoveryLock.ChainID = ""
			delete(blacklist.Blacklist, d.address("funder"))
			d.do(queued, &res)
			require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, res.Command.State, res.Command.Reason)
			require.EqualValues(t, 1_095, d.balance("supplier"))
		})
	}
}
