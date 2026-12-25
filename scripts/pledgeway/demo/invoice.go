package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	sdk "github.com/cosmos/cosmos-sdk/types"
	grpctypes "github.com/cosmos/cosmos-sdk/types/grpc"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distribution "github.com/cosmos/cosmos-sdk/x/distribution/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/grpc/metadata"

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
	namespace   = "invoices"
	invoice     = namespace + "/R1"
	vault       = namespace + "/advances"
	reservation = namespace + "/R1-advance"
	queue       = namespace + "/funding"
	intentType  = namespace + "/fund-invoice"
	buyerBooks  = namespace + "/buyer"
	bankFeed    = namespace + "/servicer"
	keyID       = "k1"
	treasury    = "treasury" // the community pool, which no key controls

	payloadSchema = "message FundPayload { string obligation = 1; string vault = 2; string reservation = 3; " +
		"string supplier = 4; string denom = 5; string amount = 6; string approval = 7; }"
)

func dollars(n int64) math.Int { return math.NewInt(n).MulRaw(1_000_000) }

var (
	face    = dollars(100_000)
	advance = dollars(95_000)
	first   = dollars(60_000)
	second  = dollars(40_000)
)

type demo struct {
	*node
	evidence
	stage string
	// waterfall says who shares what the buyer pays, in order.
	waterfall []obligations.Tier
}

func (d *demo) run(ctx context.Context) error {
	for _, stage := range []struct {
		name string
		do   func(context.Context) error
	}{
		{"describe the network", d.describe},
		{"open the desk", d.openDesk},
		{"approve the invoice", d.approve},
		{"fund the vault", d.fundVault},
		{"advance once", d.advanceOnce},
		{"repeat the advance", d.repeatAdvance},
		{"record the collection", d.collect},
		{"remit and close", d.remit},
		{"read the books", d.readBooks},
	} {
		d.stage = stage.name
		fmt.Println("==", stage.name)
		if err := stage.do(ctx); err != nil {
			return fmt.Errorf("%s: %w", stage.name, err)
		}
	}
	return nil
}

func (d *demo) address(name string) string { return d.Accounts[name] }

func (d *demo) coin(amount math.Int) sdk.Coin { return sdk.NewCoin(d.Denom, amount) }

// send commits a transaction that has to succeed.
func (d *demo) send(ctx context.Context, title, signer string, msg sdk.Msg, into proto.Message) (*step, error) {
	hash, err := d.broadcast(ctx, signer, msg)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", title, err)
	}
	s, err := d.record(ctx, title, signer, hash, msg, into)
	if err == nil && s.Code != 0 {
		err = fmt.Errorf("%s: %s", title, s.Refused)
	}
	return s, err
}

// refuse commits a transaction that has to fail with a reason.
func (d *demo) refuse(ctx context.Context, title, signer string, msg sdk.Msg, reason string) error {
	hash, err := d.broadcast(ctx, signer, msg)
	if err != nil {
		return fmt.Errorf("%s: %w", title, err)
	}
	s, err := d.record(ctx, title, signer, hash, msg, nil)
	if err != nil {
		return err
	}
	s.Attack = true
	actual := s.Refused
	if s.Code != 0 && strings.Contains(actual, reason) {
		actual = reason // the rest of the message is in the step
	}
	d.expect(title, reason, actual)
	return nil
}

func (d *demo) record(ctx context.Context, title, signer, hash string, msg sdk.Msg, into proto.Message) (*step, error) {
	res, err := d.result(ctx, hash)
	if err != nil {
		return nil, err
	}
	s := &step{Stage: d.stage, Description: title, SignerRole: signer, Signer: d.address(signer), Type: sdk.MsgTypeURL(msg), TxHash: hash,
		Height: res.Height, GasUsed: res.GasUsed, Code: res.Code}
	d.Steps = append(d.Steps, s)
	if s.Message, err = d.json(msg); err != nil {
		return nil, err
	}
	fmt.Printf("%6d %.12s %s\n", s.Height, hash, title)
	at := atHeight(ctx, s.Height)
	for _, b := range []struct {
		address string
		into    *string
	}{
		{d.address("funder"), &s.Balances.Funder}, {d.address("supplier"), &s.Balances.Supplier},
		{d.address("collection"), &s.Balances.Collection}, {d.address(treasury), &s.Balances.Treasury},
		{d.Network.EscrowAccount, &s.Balances.Escrow},
	} {
		amount, err := d.balance(at, b.address, d.Denom)
		if err != nil {
			return nil, err
		}
		*b.into = amount.String()
	}
	if res.Code != 0 {
		s.Refused = res.RawLog
		return s, nil
	}
	if into != nil {
		if err := response(res, into); err != nil {
			return nil, err
		}
		s.Response, err = d.json(into)
	}
	return s, err
}

func (d *demo) expect(name string, expected, actual any) {
	c := check{Name: name, Expected: fmt.Sprint(expected), Actual: fmt.Sprint(actual)}
	c.Passed = c.Expected == c.Actual
	d.Checks = append(d.Checks, c)
	mark := "ok"
	if !c.Passed {
		mark = "FAILED, expected " + c.Expected
	}
	fmt.Printf("       %s: %s %s\n", c.Name, c.Actual, mark)
}

// latest returns the last committed height and its time.
func (d *demo) latest(ctx context.Context) (int64, time.Time, error) {
	res, err := cmtservice.NewServiceClient(d.conn).GetLatestBlock(ctx, &cmtservice.GetLatestBlockRequest{})
	if err != nil {
		return 0, time.Time{}, err
	}
	return res.SdkBlock.Header.Height, res.SdkBlock.Header.Time, nil
}

// atHeight makes queries read the state after that block.
func atHeight(ctx context.Context, height int64) context.Context {
	return metadata.AppendToOutgoingContext(ctx, grpctypes.GRPCBlockHeightHeader, strconv.FormatInt(height, 10))
}

// snapshot reads every balance at one height.
func (d *demo) snapshot(ctx context.Context, stage string) (snapshot, error) {
	height, _, err := d.latest(ctx)
	if err != nil {
		return snapshot{}, err
	}
	ctx = atHeight(ctx, height)
	s := snapshot{Stage: stage, Height: height, Accounts: map[string]string{}, VaultAvailable: "0", VaultReserved: "0"}
	for name, address := range d.Accounts {
		if name == "validator" {
			continue
		}
		amount, err := d.balance(ctx, address, d.Denom)
		if err != nil {
			return s, err
		}
		s.Accounts[name] = amount.String()
	}
	escrow, err := d.balance(ctx, d.Network.EscrowAccount, d.Denom)
	if err != nil {
		return s, err
	}
	s.Escrow = escrow.String()
	if len(d.Balances) > 0 {
		ledger, err := collateral.NewQueryClient(d.conn).Available(ctx, &collateral.QueryAvailableRequest{Vault: vault, Denom: d.Denom})
		if err != nil {
			return s, err
		}
		s.VaultAvailable, s.VaultReserved = ledger.Available.String(), ledger.Reserved.String()
	}
	d.Balances = append(d.Balances, s)
	return s, nil
}

func (d *demo) describe(ctx context.Context) error {
	if _, err := policy.NewQueryClient(d.conn).Namespace(ctx, &policy.QueryNamespaceRequest{Name: namespace}); err == nil {
		return fmt.Errorf("this chain has already run the demo; make a new one with localnet up --reset")
	}
	versions, err := upgradetypes.NewQueryClient(d.conn).ModuleVersions(ctx, &upgradetypes.QueryModuleVersionsRequest{})
	if err != nil {
		return err
	}
	d.Accounts[treasury] = obligations.CommunityPoolAddress().String()
	d.Network = networkEvidence{
		ChainID: d.ChainID, Build: d.Build, GenesisSHA256: d.GenesisSHA256, ModuleVersions: map[string]uint64{},
		Denom: d.Denom, DenomExponent: d.DenomExponent, GasDenom: d.GasDenom, Accounts: d.Accounts,
		EscrowAccount: authtypes.NewModuleAddress(collateral.ModuleName).String(),
	}
	for _, m := range versions.ModuleVersions {
		d.Network.ModuleVersions[m.Name] = m.Version
	}
	d.Terms = map[string]string{"face": face.String(), "advance": advance.String(),
		"first_remittance": first.String(), "second_remittance": second.String()}
	_, err = d.snapshot(ctx, "start")
	return err
}

// openDesk sets up what one desk needs once: a namespace, the two parties
// whose word it accepts, a vault with its rules, an intent type and a queue.
func (d *demo) openDesk(ctx context.Context) error {
	funder := d.address("funder")
	if _, err := d.send(ctx, "The funder takes a namespace", "funder",
		&policy.MsgCreateNamespace{Owner: funder, Name: namespace}, nil); err != nil {
		return err
	}
	for _, issuer := range []struct{ id, account, schema string }{
		{buyerBooks, "buyer", obligations.SchemaBuyerApproval}, {bankFeed, "servicer", obligations.SchemaClearedReceipt},
	} {
		record, err := d.keys.Key(issuer.account)
		if err != nil {
			return err
		}
		public, err := record.GetPubKey()
		if err != nil {
			return err
		}
		if _, err := d.send(ctx, "The funder accepts statements signed by the "+issuer.account, "funder", &attestation.MsgRegisterIssuer{
			Signer: funder,
			Issuer: attestation.Issuer{Id: issuer.id, Admin: d.address(issuer.account), Recovery: d.address("recovery"),
				Schemas: []string{issuer.schema}, Subjects: []string{namespace + "/*"}},
			Key: attestation.IssuerKey{KeyId: keyID, Type: attestation.KeyType_KEY_TYPE_SECP256K1, PublicKey: public.Bytes()},
		}, nil); err != nil {
			return err
		}
	}
	if _, err := d.send(ctx, "The funder opens an empty vault", "funder", &collateral.MsgCreateVault{
		Owner: funder, Id: vault, Handlers: []string{expected.HandlerFund}, Denoms: []string{d.Denom},
		Backend: collateral.Backend_BACKEND_ESCROW,
	}, nil); err != nil {
		return err
	}
	if _, err := d.send(ctx, "The funder limits what can leave the vault", "funder", &policy.MsgSetRules{
		Signer: funder,
		Rules: policy.Rules{
			Scope: vault, Admin: funder, Guardian: d.address("guardian"), Recovery: []string{d.address("recovery")},
			RecoveryThreshold: 1, RelaxationDelayBlocks: 10,
			Grants: []policy.Grant{{Principal: funder, Denom: d.Denom, MaxAmount: advance,
				Actions: []string{expected.ActionConsume, expected.ActionReserve, expected.ActionWithdraw}}},
			Budgets: []policy.Budget{{Denom: d.Denom, Capacity: advance, RefillPerBlock: math.ZeroInt()}},
			Reason:  "one advance at a time",
		},
	}, nil); err != nil {
		return err
	}
	if _, err := d.send(ctx, "The funder publishes the funding instruction's format", "funder", &intents.MsgRegisterType{
		Publisher: funder, Name: intentType, Version: 1, Schema: payloadSchema,
		Handler: expected.HandlerFund, FillRule: intents.FillRule_FILL_RULE_EXACT,
	}, nil); err != nil {
		return err
	}
	_, err := d.send(ctx, "The funder opens a public queue that the relay works", "funder", &topics.MsgCreateTopic{
		Owner: funder, Topic: topics.Topic{Id: queue, Visibility: topics.Visibility_VISIBILITY_PUBLIC,
			Publishers: []string{d.address("relay")}, Executors: []string{d.address("relay")},
			Handlers: []string{expected.HandlerIntentFill}},
	}, nil)
	return err
}

// attest has an account sign a statement off chain and the relay submit it.
func (d *demo) attest(ctx context.Context, title, account, document string, s attestation.Statement, claims pledgeway.Marshaler) (string, error) {
	_, now, err := d.latest(ctx)
	if err != nil {
		return "", err
	}
	s.ChainId, s.Audience, s.Subject, s.KeyId = d.ChainID, namespace, invoice, keyID
	s.IssuedUnixTime, s.Expires = now.Unix(), pledgeway.Deadline{UnixTime: now.Add(30 * 24 * time.Hour).Unix()}
	if s.Claims, err = claims.Marshal(); err != nil {
		return "", err
	}
	paper, err := d.signOffChain(account, pledgeway.StatementDomain, &s)
	if err != nil {
		return "", err
	}
	d.Documents[document] = paper
	msg := &attestation.MsgSubmitAttestation{Submitter: d.address("relay"), Statement: s, Signature: paper.signature}
	var res attestation.MsgSubmitAttestationResponse
	if _, err := d.send(ctx, title, "relay", msg, &res); err != nil {
		return "", err
	}
	return res.Id, nil
}

func (d *demo) approval() string { return d.Terms["approval"] }

// shares reads the servicing fee from the chain's parameters and gives the
// funder the rest. Governance may not have set a fee, and then all of it is
// the funder's.
func (d *demo) shares(ctx context.Context) error {
	res, err := obligations.NewQueryClient(d.conn).Params(ctx, &obligations.QueryParamsRequest{})
	if err != nil {
		return err
	}
	d.waterfall = []obligations.Tier{{Recipient: d.address("funder"), Fixed: math.ZeroInt(), Label: "funder"}}
	bps, recipient := res.Params.ServicingFeeBps, res.Params.ServicingFeeRecipient
	d.Terms["servicing_fee_bps"] = strconv.FormatUint(uint64(bps), 10)
	if bps == 0 {
		return nil
	}
	if recipient != d.address(treasury) {
		return fmt.Errorf("the servicing fee goes to %s, which is not the community treasury", recipient)
	}
	d.waterfall = append([]obligations.Tier{{Recipient: recipient, Bps: bps, Fixed: math.ZeroInt(), Label: "servicing"}}, d.waterfall...)
	return nil
}

func (d *demo) approve(ctx context.Context) error {
	if err := d.shares(ctx); err != nil {
		return err
	}
	_, now, err := d.latest(ctx)
	if err != nil {
		return err
	}
	terms := obligations.Terms{
		Supplier: d.address("supplier"), Funder: d.address("funder"), Servicer: d.address("servicer"), Resolver: d.address("resolver"),
		BuyerIssuer: buyerBooks, ServicerIssuer: bankFeed, Currency: "USD", Face: face,
		SettlementDenom: d.Denom, Advance: advance, DueUnixTime: now.Add(60 * 24 * time.Hour).Unix(),
		TermsHash: pledgeway.Hash([]byte("Assignment of invoice R1, test agreement")), WaterfallVersion: 1,
		Waterfall: d.waterfall, SameUnit: true,
	}
	open := func(waterfall []obligations.Tier) *obligations.MsgOpenObligation {
		t := terms
		t.Waterfall = waterfall
		return &obligations.MsgOpenObligation{Signer: d.address("supplier"), Id: invoice, Terms: t}
	}
	if len(d.waterfall) > 1 {
		if err := d.refuse(ctx, "Terms that leave out the servicing fee are refused", "supplier", open(d.waterfall[1:]), "servicing fee"); err != nil {
			return err
		}
		lower := slices.Clone(d.waterfall)
		lower[0].Bps--
		if err := d.refuse(ctx, "Terms that lower the servicing fee are refused", "supplier", open(lower), "servicing fee"); err != nil {
			return err
		}
	}
	var opened obligations.MsgOpenObligationResponse
	if _, err := d.send(ctx, "The supplier proposes invoice R1 with its terms", "supplier", open(d.waterfall), &opened); err != nil {
		return err
	}
	id, err := d.attest(ctx, "The relay delivers the buyer's signed approval", "buyer", "buyer_approval",
		attestation.Statement{Schema: obligations.SchemaBuyerApproval, Issuer: buyerBooks, SourceRecordId: "approval-R1"},
		&obligations.BuyerApproval{Obligation: invoice, Commitment: opened.Commitment, Supplier: terms.Supplier,
			SettlementDenom: terms.SettlementDenom, Face: face, Advance: advance})
	if err != nil {
		return err
	}
	d.Terms["approval"] = id
	_, err = d.send(ctx, "The relay attaches the approval to R1", "relay", &obligations.MsgApprove{
		Signer: d.address("relay"), Obligation: invoice, AttestationId: id}, nil)
	return err
}

func (d *demo) fundVault(ctx context.Context) error {
	funder := d.address("funder")
	if _, err := d.send(ctx, "The funder deposits 95,000", "funder", &collateral.MsgDeposit{
		Depositor: funder, OperationId: "deposit-1", Vault: vault, Amount: d.coin(advance)},
		&collateral.MsgDepositResponse{}); err != nil {
		return err
	}
	_, now, err := d.latest(ctx)
	if err != nil {
		return err
	}
	if _, err := d.send(ctx, "The funder reserves it for the supplier of R1", "funder", &collateral.MsgReserve{
		Signer: funder, Id: reservation, Vault: vault, Amount: d.coin(advance), Beneficiary: d.address("supplier"),
		Purpose: invoice, Handler: expected.HandlerFund, Expires: pledgeway.Deadline{UnixTime: now.Add(7 * 24 * time.Hour).Unix()},
	}, nil); err != nil {
		return err
	}
	s, err := d.snapshot(ctx, "funds reserved")
	if err != nil {
		return err
	}
	d.expect("The vault holds the advance", advance, s.VaultReserved)
	d.expect("The supplier has not been paid", 0, s.Accounts["supplier"])
	return nil
}

// consumer works the queue. It keeps its place in a file, as a real one
// would, and saves it only after the work is done.
type consumer struct {
	*demo
	cursor string
}

func (c consumer) position() (uint64, error) {
	raw, err := os.ReadFile(c.cursor)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(string(raw), 10, 64)
}

func (c consumer) next(ctx context.Context) (*topics.QueryEntriesResponse, error) {
	after, err := c.position()
	if err != nil {
		return nil, err
	}
	return topics.NewQueryClient(c.conn).Entries(ctx, &topics.QueryEntriesRequest{Topic: queue, After: after, Limit: 10})
}

func (c consumer) save(cursor uint64) error {
	return os.WriteFile(c.cursor, []byte(strconv.FormatUint(cursor, 10)), 0o600)
}

func command(entries []topics.Entry) string {
	for _, e := range entries {
		if e.Kind == topics.EntryKind_ENTRY_KIND_COMMAND {
			return e.CommandId
		}
	}
	return ""
}

func (d *demo) fill(id string) ([]byte, error) {
	return (&intents.FillCommand{IntentId: d.Terms["intent"], FillId: id, Quantity: advance}).Marshal()
}

func (d *demo) enqueue(id string, body []byte) *topics.MsgEnqueue {
	return &topics.MsgEnqueue{Publisher: d.address("relay"), Topic: queue, CommandId: id,
		Handler: expected.HandlerIntentFill, HandlerVersion: 1, Body: body}
}

func (d *demo) execute(id string) *topics.MsgExecute {
	return &topics.MsgExecute{Executor: d.address("relay"), Topic: queue, CommandId: id}
}

func (d *demo) advanceOnce(ctx context.Context) error {
	_, now, err := d.latest(ctx)
	if err != nil {
		return err
	}
	payload, err := (&obligations.FundPayload{Obligation: invoice, Vault: vault, Reservation: reservation,
		Supplier: d.address("supplier"), Denom: d.Denom, Amount: advance, Approval: d.approval()}).Marshal()
	if err != nil {
		return err
	}
	doc := intents.IntentDoc{
		ChainId: d.ChainID, Type: intentType, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(payloadSchema)),
		Principal: d.address("funder"), Nonce: "fund-R1", Deadline: pledgeway.Deadline{UnixTime: now.Add(24 * time.Hour).Unix()},
		Denom: d.Denom, Quantity: advance, Payload: payload, Executors: []string{d.address("relay")},
	}
	paper, err := d.signOffChain("funder", pledgeway.IntentDomain, &doc)
	if err != nil {
		return err
	}
	d.Documents["funding_intent"] = paper

	// The relay carries the instruction, so it could try to change the payee.
	forged := doc
	if forged.Payload, err = (&obligations.FundPayload{Obligation: invoice, Vault: vault, Reservation: reservation,
		Supplier: d.address("relay"), Denom: d.Denom, Amount: advance, Approval: d.approval()}).Marshal(); err != nil {
		return err
	}
	if err := d.refuse(ctx, "The relay names itself as payee in the signed instruction", "relay", &intents.MsgSubmitIntent{
		Submitter: d.address("relay"), Doc: forged, PublicKey: paper.publicKey, Signature: paper.signature}, "signature"); err != nil {
		return err
	}
	var submitted intents.MsgSubmitIntentResponse
	for _, account := range []string{"relay", "buyer"} {
		if _, err := d.send(ctx, "The "+account+" submits the funder's signed instruction", account, &intents.MsgSubmitIntent{
			Submitter: d.address(account), Doc: doc, PublicKey: paper.publicKey, Signature: paper.signature}, &submitted); err != nil {
			return err
		}
		d.expect("The instruction's ID is the hash of what was signed", paper.SHA256, submitted.IntentId)
	}
	d.expect("The second submission found the first", true, submitted.Existing)
	d.Terms["intent"] = submitted.IntentId

	body, err := d.fill("advance")
	if err != nil {
		return err
	}
	if _, err := d.send(ctx, "The relay queues the advance", "relay", d.enqueue("fund-R1", body), &topics.MsgEnqueueResponse{}); err != nil {
		return err
	}

	// The consumer sends the payment, and before it learns the result the
	// node is killed and the consumer forgets where it was.
	worker := consumer{d, filepath.Join(d.home, "consumer.cursor")}
	entries, err := worker.next(ctx)
	if err != nil {
		return err
	}
	id := command(entries.Entries)
	d.expect("The consumer finds the queued command", "fund-R1", id)
	hash, err := d.broadcast(ctx, "relay", d.execute(id))
	if err != nil {
		return err
	}
	sent, _, err := d.latest(ctx)
	if err != nil {
		return err
	}
	killed := sent
	for killed < sent+2 {
		time.Sleep(50 * time.Millisecond)
		if killed, _, err = d.latest(ctx); err != nil {
			return err
		}
	}
	before, after, err := d.restart()
	if err != nil {
		return err
	}
	resumed, _, err := d.latest(ctx)
	if err != nil {
		return err
	}
	d.Restart = &restart{Signal: "SIGKILL", PIDBefore: before, PIDAfter: after, KilledAt: killed, ResumedAt: resumed, UnreadTx: hash}
	d.expect("A different process continues the chain", true, before != after && resumed >= killed)

	var executed topics.MsgExecuteResponse
	s, err := d.record(ctx, "The relay runs the queued advance", "relay", hash, d.execute(id), &executed)
	if err != nil {
		return err
	}
	if s.Code != 0 {
		return fmt.Errorf("the advance: %s", s.Refused)
	}
	d.expect("The command succeeded", topics.CommandState_COMMAND_STATE_SUCCEEDED, executed.Command.State)
	if len(executed.Command.Effects) == 0 {
		return fmt.Errorf("the command names no effect: %s", executed.Command.Reason)
	}
	for _, effect := range executed.Command.Effects {
		d.expect("Its "+effect.Kind+" effect names this transaction", hash, effect.TxHash)
	}
	balances, err := d.snapshot(ctx, "advance paid")
	if err != nil {
		return err
	}
	d.expect("The supplier received the advance", advance, balances.Accounts["supplier"])
	d.expect("The vault is empty", 0, balances.Escrow)

	// Restarted from its old position, the consumer does the work again.
	if entries, err = worker.next(ctx); err != nil {
		return err
	}
	d.expect("The restarted consumer finds the same command", "fund-R1", command(entries.Entries))
	var again topics.MsgExecuteResponse
	if _, err := d.send(ctx, "The relay runs the same command again", "relay", d.execute(command(entries.Entries)), &again); err != nil {
		return err
	}
	d.expect("It gets the original result", true, sameJSON(d, &executed, &again))
	return worker.save(entries.Cursor)
}

func sameJSON(d *demo, a, b proto.Message) bool {
	x, err := d.json(a)
	if err != nil {
		return false
	}
	y, err := d.json(b)
	return err == nil && bytes.Equal(x, y)
}

// repeatAdvance tries the other ways to pay the supplier twice.
func (d *demo) repeatAdvance(ctx context.Context) error {
	body, err := d.fill("advance")
	if err != nil {
		return err
	}
	var queued topics.MsgEnqueueResponse
	if _, err := d.send(ctx, "The relay queues the same command again", "relay", d.enqueue("fund-R1", body), &queued); err != nil {
		return err
	}
	d.expect("The queue already had it", true, queued.Existing)

	other, err := d.fill("advance-again")
	if err != nil {
		return err
	}
	if err := d.refuse(ctx, "Different work under a used command ID is refused", "relay", d.enqueue("fund-R1", other), pledgeway.ErrConflict.Error()); err != nil {
		return err
	}
	if _, err := d.send(ctx, "The relay queues a second advance under a new ID", "relay", d.enqueue("fund-R1-again", other), nil); err != nil {
		return err
	}
	var executed topics.MsgExecuteResponse
	s, err := d.send(ctx, "The relay runs the second advance", "relay", d.execute("fund-R1-again"), &executed)
	if err != nil {
		return err
	}
	// The transaction succeeds and records that the command was refused.
	s.Attack, s.Refused = true, executed.Command.Reason
	d.expect("The used instruction pays nothing more", topics.CommandState_COMMAND_STATE_REJECTED, executed.Command.State)
	if err := d.refuse(ctx, "A direct fill of the used instruction is refused", "relay", &intents.MsgFill{
		Executor: d.address("relay"), IntentId: d.Terms["intent"], FillId: "direct", Quantity: advance}, pledgeway.ErrState.Error()); err != nil {
		return err
	}
	balances, err := d.snapshot(ctx, "advance repeated")
	if err != nil {
		return err
	}
	d.expect("The supplier still has one advance", advance, balances.Accounts["supplier"])
	return nil
}

func (d *demo) collect(ctx context.Context) error {
	before := d.Balances[len(d.Balances)-1].Accounts["funder"]
	receipt, err := d.attest(ctx, "The relay delivers the servicer's signed receipt for 100,000", "servicer", "cleared_receipt",
		attestation.Statement{Schema: obligations.SchemaClearedReceipt, Issuer: bankFeed, SourceRecordId: "bank-credit-7781"},
		&obligations.ClearedReceipt{Currency: "USD", Amount: face})
	if err != nil {
		return err
	}
	record := func(operation string) *obligations.MsgRecordCollection {
		return &obligations.MsgRecordCollection{Servicer: d.address("servicer"), OperationId: operation, AttestationId: receipt,
			Allocations: []obligations.Allocation{{Obligation: invoice, Amount: face, SettlementAmount: math.ZeroInt()}}}
	}
	var res obligations.MsgRecordCollectionResponse
	if _, err := d.send(ctx, "The servicer books the receipt against R1", "servicer", record("collect-1"), &res); err != nil {
		return err
	}
	d.expect("The receipt is fully used", 0, res.Unallocated)
	if err := d.refuse(ctx, "The same receipt under a new ID is refused", "servicer", record("collect-2"), pledgeway.ErrInsufficient.Error()); err != nil {
		return err
	}
	s, err := d.snapshot(ctx, "collection recorded")
	if err != nil {
		return err
	}
	d.expect("A receipt alone does not pay the funder", before, s.Accounts["funder"])
	return nil
}

// outstanding is what R1's waterfall still owes.
func (d *demo) outstanding(ctx context.Context) (obligations.ObligationState, math.Int, error) {
	res, err := obligations.NewQueryClient(d.conn).Obligation(ctx, &obligations.QueryObligationRequest{Id: invoice})
	if err != nil {
		return 0, math.Int{}, err
	}
	owed := math.ZeroInt()
	for _, tier := range res.Tiers {
		owed = owed.Add(tier.Due).Sub(tier.Paid)
	}
	return res.Obligation.State, owed, nil
}

// remittance is a transfer from the collection account and its booking.
type remittance struct {
	transfer string
	tier     uint32
	amount   math.Int
}

func (d *demo) book(operation string, r remittance) *obligations.MsgRecordRemittance {
	return &obligations.MsgRecordRemittance{Servicer: d.address("servicer"), OperationId: operation, TransferId: r.transfer,
		Allocations: []obligations.Allocation{{Obligation: invoice, Tier: r.tier, Amount: r.amount, SettlementAmount: math.ZeroInt()}}}
}

// payOut shares out the part of the collected money between two running
// totals. Taking the shares from the totals keeps the fee the same however
// the money is split into payments. It returns the last remittance, which is
// the funder's, and the obligations that it closed.
func (d *demo) payOut(ctx context.Context, name string, from, to math.Int) (last remittance, closed []string, err error) {
	before, after := obligations.Due(d.waterfall, from), obligations.Due(d.waterfall, to)
	for i, tier := range d.waterfall {
		last = remittance{tier: uint32(i), amount: after[i].Sub(before[i])}
		if last.amount.IsZero() {
			continue
		}
		who := "the funder"
		if tier.Bps > 0 {
			who = "the community treasury its fee,"
		}
		operation := name + "-" + tier.Label
		var sent obligations.MsgTransferResponse
		if _, err = d.send(ctx, fmt.Sprintf("The collection account pays %s %s", who, inDollars(last.amount)), "collection", &obligations.MsgTransfer{
			Payer: d.address("collection"), OperationId: "remit-" + operation, Beneficiary: tier.Recipient, Amount: d.coin(last.amount),
			Servicer: d.address("servicer")}, &sent); err != nil {
			return
		}
		last.transfer = sent.TransferId
		var booked obligations.MsgRecordRemittanceResponse
		if _, err = d.send(ctx, "The servicer books that payment", "servicer", d.book("book-"+operation, last), &booked); err != nil {
			return
		}
		closed = booked.Closed
	}
	return
}

// inDollars writes a whole number of dollars.
func inDollars(amount math.Int) string {
	s := amount.QuoRaw(1_000_000).String()
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func (d *demo) remit(ctx context.Context) error {
	paid, closed, err := d.payOut(ctx, "1", math.ZeroInt(), first)
	if err != nil {
		return err
	}
	d.expect("The first payments close nothing", 0, len(closed))
	state, owed, err := d.outstanding(ctx)
	if err != nil {
		return err
	}
	d.expect("R1 stays open", obligations.ObligationState_OBLIGATION_STATE_FUNDED, state)
	d.expect("40,000 is left to distribute", second, owed)
	if err := d.refuse(ctx, "The same transfer under a new ID is refused", "servicer", d.book("book-again", paid), pledgeway.ErrInsufficient.Error()); err != nil {
		return err
	}
	if _, err := d.snapshot(ctx, "first remittance"); err != nil {
		return err
	}

	if _, closed, err = d.payOut(ctx, "2", first, face); err != nil {
		return err
	}
	d.expect("The last payment closes R1", []string{invoice}, closed)
	if state, owed, err = d.outstanding(ctx); err != nil {
		return err
	}
	d.expect("R1 is closed", obligations.ObligationState_OBLIGATION_STATE_CLOSED, state)
	d.expect("Nothing is left to distribute", 0, owed)

	s, err := d.snapshot(ctx, "closed")
	if err != nil {
		return err
	}
	start := d.Balances[0]
	fee := math.ZeroInt()
	for i, due := range obligations.Due(d.waterfall, face) {
		if d.waterfall[i].Bps > 0 {
			fee = fee.Add(due)
		}
	}
	d.Terms["servicing_fee"] = fee.String()
	for _, party := range []struct {
		name   string
		change math.Int
	}{{"supplier", advance}, {"funder", face.Sub(advance).Sub(fee)}, {treasury, fee}, {"collection", face.Neg()}} {
		old, ok := math.NewIntFromString(start.Accounts[party.name])
		if !ok {
			return fmt.Errorf("unreadable balance of %s", party.name)
		}
		d.expect("Final balance of the "+party.name, old.Add(party.change), s.Accounts[party.name])
	}
	d.expect("Final balance of the escrow account", start.Escrow, s.Escrow)
	pool, err := distribution.NewQueryClient(d.conn).CommunityPool(atHeight(ctx, s.Height), &distribution.QueryCommunityPoolRequest{})
	if err != nil {
		return err
	}
	d.expect("The community treasury's own ledger shows the fee", math.LegacyNewDecFromInt(fee), pool.Pool.AmountOf(d.Denom))
	return nil
}

// readBooks saves the records a reader needs to retrace R1.
func (d *demo) readBooks(ctx context.Context) error {
	book := obligations.NewQueryClient(d.conn)
	log := topics.NewQueryClient(d.conn)
	for name, read := range map[string]func() (proto.Message, error){
		"obligation": func() (proto.Message, error) {
			return book.Obligation(ctx, &obligations.QueryObligationRequest{Id: invoice})
		},
		"journal": func() (proto.Message, error) {
			return book.Journal(ctx, &obligations.QueryJournalRequest{Obligation: invoice})
		},
		"topic_entries": func() (proto.Message, error) {
			return log.Entries(ctx, &topics.QueryEntriesRequest{Topic: queue, Limit: 100})
		},
		"commands": func() (proto.Message, error) {
			return log.Commands(ctx, &topics.QueryCommandsRequest{Topic: queue})
		},
		"intent": func() (proto.Message, error) {
			return intents.NewQueryClient(d.conn).Intent(ctx, &intents.QueryIntentRequest{Id: d.Terms["intent"]})
		},
		"reservation": func() (proto.Message, error) {
			return collateral.NewQueryClient(d.conn).Reservation(ctx, &collateral.QueryReservationRequest{Id: reservation})
		},
		"attestations": func() (proto.Message, error) {
			return attestation.NewQueryClient(d.conn).AttestationsBySubject(ctx, &attestation.QueryAttestationsBySubjectRequest{Audience: namespace, Subject: invoice})
		},
		"budget": func() (proto.Message, error) {
			return policy.NewQueryClient(d.conn).Budget(ctx, &policy.QueryBudgetRequest{Scope: vault, Denom: d.Denom})
		},
	} {
		m, err := read()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if d.State[name], err = d.json(m); err != nil {
			return err
		}
	}
	var journal obligations.QueryJournalResponse
	if err := d.ctx.Codec.UnmarshalJSON(d.State["journal"], &journal); err != nil {
		return err
	}
	funded := 0
	for _, e := range journal.Entries {
		if e.Kind == obligations.EntryKind_ENTRY_KIND_FUNDED {
			funded++
		}
	}
	d.expect("The journal shows one funding", 1, funded)
	return nil
}
