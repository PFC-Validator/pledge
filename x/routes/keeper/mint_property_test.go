package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/routes/cctp"
	"github.com/terra-money/core/v2/x/routes/types"
)

const (
	latePool  = "acme/late"
	lateRoute = "acme/late-route"
)

// payment is one attested message of the model.
type payment struct {
	message, attestation []byte
	fits                 bool // the terms of its request
	amount               int64
	mint                 string
	height               int64
	credited             bool
}

// order is one request of the model with the messages that name it.
type order struct {
	terms          types.Terms
	opened, burned bool
	attested       *payment
	payments       []*payment
}

// mintModel is what the account should look like.
type mintModel struct {
	created                     bool
	balance, books, unconfirmed int64
}

// TestRandomMints takes requests, mints, gifts, bookings, corrections, losses
// and restarts in any order, before and after the account is created. A model
// of three sums says which steps must succeed and what the account shows.
func TestRandomMints(t *testing.T) {
	worked, failed := map[string]int{}, map[string]int{}
	for seed := range int64(40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomMints(t, seed, worked, failed) })
	}
	for _, step := range []string{"attest", "mint", "confirm", "book", "credit"} {
		require.Positive(t, worked[step], step)
		require.Positive(t, failed[step], step)
	}
	for _, step := range []string{"open", "debit", "resume", "dispatch", "recover", "restart", "attest a booked mint"} {
		require.Positive(t, worked[step], step)
	}
}

func randomMints(t *testing.T, seed int64, worked, failed map[string]int) {
	r := rand.New(rand.NewSource(seed)) //nolint:gosec // the test must repeat
	f := newFixture(t)
	address := types.AccountAddress(latePool)
	var m mintModel
	var orders []*order
	position := func() types.Position {
		res, err := f.query.Account(f.ctx, &types.QueryAccountRequest{Id: latePool})
		require.NoError(t, err)
		return res.Positions[0]
	}
	missing := func() int64 { return max(m.books+m.unconfirmed-m.balance, 0) }
	did := func(step string, err error) bool {
		if err != nil {
			failed[step]++
			return false
		}
		worked[step]++
		return true
	}
	must := func(step string, want bool, err error) bool {
		t.Helper()
		require.Equal(t, want, err == nil, "%s: %v", step, err)
		return did(step, err)
	}
	correct := func(kind types.MovementKind, op string, amount int64) error {
		_, err := f.msg.Correct(f.ctx, &types.MsgCorrect{Owner: owner, OperationId: op, Account: latePool, Denom: usd, Kind: kind, Amount: n(amount), Reference: "by hand"})
		return err
	}
	// spend runs a step that may pay out of the account.
	spend := func(step string, do func() error) {
		held := !m.created || missing() > 0 || position().Ledger.Incident != 0
		err := do()
		paid := m.balance - f.balance(address)
		if held || err != nil {
			require.Zero(t, paid, "a short account pays")
		}
		m.balance, m.books = m.balance-paid, m.books-paid
		did(step, err)
	}

	for i := range 250 {
		op := fmt.Sprintf("op%d", i)
		if len(orders) == 0 || len(orders) < 8 && r.Intn(12) == 0 {
			o := &order{terms: f.terms(fmt.Sprintf("acme/m%d", len(orders)), lateRoute, 100, 60, 2)}
			commitment, err := o.terms.Commitment(f.ctx.ChainID())
			require.NoError(t, err)
			for range 1 + r.Intn(3) {
				p := &payment{fits: r.Intn(4) > 0, amount: 98}
				message := f.message(commitment, 100, 2)
				if !p.fits {
					p.amount = 48
					message = f.message(commitment, 50, 2)
				}
				message.MintRecipient = cctp.Word(address)
				p.message, p.attestation = f.attest(message)
				o.payments = append(o.payments, p)
			}
			orders = append(orders, o)
		}
		o := orders[r.Intn(len(orders))]
		p, id := o.payments[r.Intn(len(o.payments))], o.terms.Request
		final := p.mint != "" && p.height < f.ctx.BlockHeight()
		booked := p.credited && o.attested != p

		switch r.Intn(16) {
		case 0:
			if m.created || r.Intn(3) > 0 {
				break
			}
			f.ok(f.msg.CreateAccount(f.ctx, &types.MsgCreateAccount{Owner: owner, Id: latePool, Denoms: []string{usd}}))
			c := f.config()
			c.Account = latePool
			f.route(lateRoute, c)
			m.created, m.books = true, max(m.balance-m.unconfirmed, 0)
		case 1:
			_, err := f.msg.OpenRequest(f.ctx, &types.MsgOpenRequest{Applicant: applicant, Terms: o.terms})
			if did("open", err) {
				o.opened = true
			}
		case 2:
			_, err := f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: observer, Request: id, Burn: burn("tx-" + nameOf(id))})
			if must("burn", o.opened, err) {
				o.burned = true
			}
		case 3, 4:
			_, err := f.msg.ConfirmAttestation(f.ctx, &types.MsgConfirmAttestation{Signer: stranger, Request: id, Message: p.message, Attestation: p.attestation})
			free := o.burned && o.attested == nil && p.fits
			if free && booked {
				worked["attest a booked mint"]++
			}
			if must("attest", free && !booked || o.attested == p, err) {
				o.attested = p
			}
		case 5, 6:
			res, err := f.msg.SimulateMint(f.ctx, &types.MsgSimulateMint{Signer: stranger, Message: p.message, Attestation: p.attestation})
			if must("mint", p.mint == "", err) {
				p.mint, p.height = res.Mint, f.ctx.BlockHeight()
				m.balance, m.unconfirmed = m.balance+p.amount, m.unconfirmed+p.amount
			}
		case 7, 8:
			_, err := f.msg.ConfirmMint(f.ctx, &types.MsgConfirmMint{Signer: stranger, Request: id, Mint: p.mint})
			if must("confirm", o.attested == p && final, err) && !p.credited {
				p.credited = true
				m.books, m.unconfirmed = m.books+p.amount, m.unconfirmed-p.amount
			}
		case 9, 10:
			_, err := f.msg.BookMint(f.ctx, &types.MsgBookMint{Owner: owner, OperationId: op, Account: latePool, Adapter: "simulated", Mint: p.mint, Message: p.message})
			claimed := o.attested == p || o.opened && o.attested == nil && p.fits
			if must("book", m.created && final && !p.credited && !claimed, err) {
				p.credited = true
				m.books, m.unconfirmed = m.books+p.amount, m.unconfirmed-p.amount
			}
		case 11:
			amount := 1 + r.Int63n(20)
			if r.Intn(2) == 0 {
				amount = 98
			}
			if must("credit", m.created && amount <= m.balance-m.books-m.unconfirmed, correct(types.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT, op, amount)) {
				m.books += amount
			}
		case 12:
			amount := 1 + r.Int63n(20)
			if r.Intn(2) == 0 {
				amount = -min(amount, m.balance)
			}
			f.bank.add(f.ctx, address, sdk.Coin{Denom: usd, Amount: n(amount)})
			m.balance += amount
		case 13:
			if !m.created || position().Ledger.Incident == 0 {
				break
			}
			i, err := f.query.Incident(f.ctx, &types.QueryIncidentRequest{Id: position().Ledger.Incident})
			require.NoError(t, err)
			if left := i.Incident.Shortfall.Sub(i.Incident.Explained).Int64(); left > 0 {
				if must("debit", left <= m.books, correct(types.MovementKind_MOVEMENT_KIND_CORRECTION_DEBIT, op, left)) {
					m.books -= left
				}
			}
			sample, err := f.msg.ObserveBalance(f.ctx, &types.MsgObserveBalance{Signer: stranger, Account: latePool, Denom: usd})
			require.NoError(t, err)
			_, err = f.msg.Resume(f.ctx, &types.MsgResume{Owner: owner, Incident: i.Incident.Id, SampleHeight: sample.Sample.Height, Reason: "explained"})
			if did("resume", err) {
				require.Zero(t, missing())
			}
		case 14:
			if r.Intn(2) == 0 {
				spend("dispatch", func() error {
					res, err := f.msg.Dispatch(f.ctx, &types.MsgDispatch{Signer: operator, Request: id})
					if err == nil && f.ibc.HasPacketCommitment(f.ctx, "", "", res.Packet.Sequence) {
						require.NoError(t, f.ack(f.packet(res.Packet.Sequence), ackOK))
					}
					return err
				})
			} else {
				spend("recover", func() error { _, err := f.recover(id); return err })
			}
		default:
			if r.Intn(3) == 0 {
				f = f.restarted()
				worked["restart"]++
			}
		}

		f.sound()
		if m.created {
			got := position()
			require.Equal(t, [4]int64{m.balance, m.books, m.unconfirmed, m.books + m.unconfirmed},
				[4]int64{got.Now.Balance.Int64(), got.Ledger.Expected().Int64(), got.Now.Unconfirmed.Int64(), got.Now.Expected.Int64()})
			require.Equal(t, missing(), got.Missing.Int64())
		}
		if r.Intn(2) == 0 {
			f.next()
		}
	}
}
