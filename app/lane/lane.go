// Package lane lets liquidations into a block that is otherwise full.
//
// Blocks take transactions in the order in which they came, so whoever fills
// them during a fall in prices delays the liquidation of a position that is
// about to cost others money. A proposer therefore puts liquidations first, up
// to a share of the block. It is the proposer's choice: no validator checks it.
package lane

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	errorsmod "cosmossdk.io/errors"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/x/auth/signing"

	"github.com/terra-money/core/v2/app/config"
	marketrisktypes "github.com/terra-money/core/v2/x/marketrisk/types"
	perpetualstypes "github.com/terra-money/core/v2/x/perpetuals/types"
)

const (
	// Share is the part of a block's gas, and of its bytes, for liquidations:
	// one in Share.
	Share = 4
	// MaxWaiting is how many liquidations a node remembers, and MaxTxBytes how
	// large each can be. The best paid stay.
	MaxWaiting = 256
	MaxTxBytes = 16 << 10
	// MaxTries and MaxTime bound what a proposer runs to choose. The time is
	// checked between two transactions.
	MaxTries = 128
	MaxTime  = 150 * time.Millisecond
	// TryGas is the least gas that a try counts for when liquidations are
	// ranked. Using up all the tries costs as much as filling the share of a
	// block of 100 million gas.
	TryGas = 200_000
	// Reserve is the part of the mempool for liquidations: one place in
	// Reserve. MaxCheckTime bounds what a node runs, between two blocks, to
	// fill it.
	Reserve      = 20
	MaxCheckTime = 150 * time.Millisecond
)

// liquidations are the messages for the lane. A queue sells through the loan
// market, so x/liquidationqueue has none.
var liquidations = []string{
	sdk.MsgTypeURL(&perpetualstypes.MsgLiquidate{}), sdk.MsgTypeURL(&marketrisktypes.MsgLiquidate{}),
}

// eventLiquidated is what both modules emit for a sale. A repeated operation
// succeeds without one.
const eventLiquidated = "PositionLiquidated"

// Options are the parts of the application that the lane uses.
type Options struct {
	Decode sdk.TxDecoder
	Ante   sdk.AnteHandler
	// Handler finds what runs a message.
	Handler func(sdk.Msg) baseapp.MsgServiceHandler
	// Sequence is an account's next sequence.
	Sequence func(sdk.Context, sdk.AccAddress) uint64
	// Markets tells whether there is anything to liquidate at all.
	Markets func(sdk.Context) bool
	// Places and Bytes are the limits of CometBFT's mempool. Without them, or
	// when it does not check its transactions again after a block, no place is
	// reserved.
	Places, Bytes int64
}

// waiting is a liquidation in the mempool.
type waiting struct {
	key    [sha256.Size]byte
	bytes  []byte
	tx     sdk.Tx
	sender string
	// ordered transactions have a sequence.
	ordered  bool
	sequence uint64
	gas      uint64
	fee      *big.Int
	arrival  uint64
	// failed is set once this node has tried it in vain.
	failed bool
}

// better orders by the price of what a transaction takes from the lane, and
// then by arrival, so that a keeper can outbid whoever stuffs it. One that has
// failed comes after all others.
func (a *waiting) better(b *waiting) int {
	if a.failed != b.failed {
		if b.failed {
			return -1
		}
		return 1
	}
	left := new(big.Int).Mul(a.fee, new(big.Int).SetUint64(max(b.gas, TryGas)))
	right := new(big.Int).Mul(b.fee, new(big.Int).SetUint64(max(a.gas, TryGas)))
	if c := right.Cmp(left); c != 0 {
		return c
	}
	if a.arrival < b.arrival {
		return -1
	}
	return 1
}

// Lane remembers the liquidations of this node's mempool. CometBFT hands a
// proposer only the first transactions that fill a block. Nothing here is
// state.
type Lane struct {
	Options

	mu       sync.Mutex
	pool     map[[sha256.Size]byte]*waiting
	arrivals uint64
	// places and bytes estimate the mempool since the last block.
	places, size int64
	checked      time.Duration
	// trial is a copy of the check state with the liquidations that took a
	// reserved place, so that one position does not fill all of them.
	trial *sdk.Context
}

func New(options Options) *Lane {
	return &Lane{Options: options, pool: map[[sha256.Size]byte]*waiting{}}
}

// read returns a transaction that holds nothing but liquidations, or nil.
func (l *Lane) read(bz []byte) *waiting {
	if len(bz) > MaxTxBytes || !slices.ContainsFunc(liquidations, func(url string) bool { return bytes.Contains(bz, []byte(url)) }) {
		return nil
	}
	tx, err := l.Decode(bz)
	if err != nil || len(tx.GetMsgs()) == 0 {
		return nil
	}
	for _, m := range tx.GetMsgs() {
		if !slices.Contains(liquidations, sdk.MsgTypeURL(m)) {
			return nil
		}
	}
	paid, ok := tx.(sdk.FeeTx)
	if !ok || paid.GetGas() == 0 {
		return nil
	}
	signed, ok := tx.(signing.SigVerifiableTx)
	if !ok {
		return nil
	}
	// A signature may leave out a public key that the account already has.
	signers, err := signed.GetSigners()
	if err != nil || len(signers) == 0 {
		return nil
	}
	signatures, err := signed.GetSignaturesV2()
	if err != nil || len(signatures) != len(signers) {
		return nil
	}
	unordered, _ := tx.(sdk.TxWithUnordered)
	return &waiting{
		key: sha256.Sum256(bz), bytes: bz, tx: tx, gas: paid.GetGas(), fee: paid.GetFee().AmountOf(config.BondDenom).BigInt(),
		sender: string(signers[0]), sequence: signatures[0].Sequence, ordered: unordered == nil || !unordered.GetUnordered(),
	}
}

// CheckTx runs check, the application's own, and remembers liquidations. When
// the mempool is almost full it takes only liquidations that work.
func (l *Lane) CheckTx(ctx func([]byte) sdk.Context, req *abci.RequestCheckTx, check func(*abci.RequestCheckTx) (*abci.ResponseCheckTx, error)) (*abci.ResponseCheckTx, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if req.Type != abci.CheckTxType_New {
		res, err := check(req)
		if err == nil && res.IsOK() {
			l.places, l.size = l.places+1, l.size+int64(len(req.Tx))
		} else if len(l.pool) > 0 {
			delete(l.pool, sha256.Sum256(req.Tx))
		}
		return res, err
	}
	if l.scarce(len(req.Tx)) && l.Markets(ctx(req.Tx)) && !l.works(ctx(req.Tx), req.Tx) {
		err := errorsmod.Wrap(sdkerrors.ErrMempoolIsFull, "the last places are for liquidations")
		return sdkerrors.ResponseCheckTxWithEvents(err, 0, 0, nil, false), nil
	}
	res, err := check(req)
	if err != nil || !res.IsOK() {
		return res, err
	}
	l.places, l.size = l.places+1, l.size+int64(len(req.Tx))
	if w := l.read(req.Tx); w != nil {
		l.remember(w)
	}
	return res, nil
}

func (l *Lane) scarce(size int) bool {
	return l.Places > 0 && l.Bytes > 0 && (l.places >= l.Places-l.Places/Reserve || l.size+int64(size) > l.Bytes-l.Bytes/Reserve)
}

func (l *Lane) works(ctx sdk.Context, bz []byte) bool {
	w := l.read(bz)
	if w == nil || l.checked >= MaxCheckTime {
		return false
	}
	began := time.Now()
	defer func() { l.checked += time.Since(began) }()
	if l.trial == nil {
		branch, _ := ctx.CacheContext()
		branch = branch.WithBlockHeight(ctx.BlockHeight() + 1)
		l.trial = &branch
	}
	attempt, keep := l.trial.CacheContext()
	if err := l.try(attempt, w); err != nil {
		return false
	}
	keep()
	return true
}

func (l *Lane) remember(w *waiting) {
	if _, ok := l.pool[w.key]; ok {
		return
	}
	l.arrivals++
	w.arrival = l.arrivals
	if len(l.pool) >= MaxWaiting {
		worst := w
		for _, o := range l.pool {
			if worst.better(o) < 0 {
				worst = o
			}
		}
		if worst == w {
			return
		}
		delete(l.pool, worst.key)
	}
	l.pool[w.key] = w
}

// Decided forgets the transactions of a block.
func (l *Lane) Decided(txs [][]byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pool) == 0 {
		return
	}
	for _, bz := range txs {
		delete(l.pool, sha256.Sum256(bz))
	}
}

// Committed starts a new count. CometBFT holds its mempool during the commit
// and then checks again what is left in it.
func (l *Lane) Committed() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.places, l.size, l.checked, l.trial = 0, 0, 0, nil
}

// PrepareProposalHandler puts the liquidations that work in front of the other
// transactions, and next fills the block as it always does. Without one it
// gives next the request as it came.
func (l *Lane) PrepareProposalHandler(next sdk.PrepareProposalHandler) sdk.PrepareProposalHandler {
	return func(ctx sdk.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
		first := l.choose(ctx, req.MaxTxBytes)
		if len(first) == 0 {
			return next(ctx, req)
		}
		chosen := make(map[string]bool, len(first))
		for _, bz := range first {
			chosen[string(bz)] = true
		}
		all := *req
		all.Txs = make([][]byte, 0, len(first)+len(req.Txs))
		all.Txs = append(all.Txs, first...)
		for _, bz := range req.Txs {
			if !chosen[string(bz)] {
				all.Txs = append(all.Txs, bz)
			}
		}
		return next(ctx, &all)
	}
}

// choose tries liquidations one after the other on a copy of the state, and
// returns those that sold something, in an order that keeps each sender's
// sequence.
func (l *Lane) choose(ctx sdk.Context, maxBytes int64) (chosen [][]byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pool) == 0 || !l.Markets(ctx) {
		return nil
	}
	began := time.Now()
	queue := make([]*waiting, 0, len(l.pool))
	for _, w := range l.pool {
		queue = append(queue, w)
	}
	slices.SortFunc(queue, (*waiting).better)

	room, limited := uint64(0), false
	if b := ctx.ConsensusParams().Block; b != nil && b.MaxGas > 0 {
		room, limited = uint64(b.MaxGas)/Share, true
	}
	size := maxBytes / Share
	branch, _ := ctx.CacheContext()
	later := map[string][]*waiting{}
	for tries := 0; len(queue) > 0 && tries < MaxTries && time.Since(began) < MaxTime; {
		w := queue[0]
		queue = queue[1:]
		length := cmttypes.ComputeProtoSizeForTxs([]cmttypes.Tx{w.bytes})
		if length > size || limited && w.gas > room {
			continue
		}
		if w.ordered {
			now := l.Sequence(branch, sdk.AccAddress(w.sender))
			if w.sequence < now {
				delete(l.pool, w.key)
				continue
			}
			// Something of the same sender comes first, perhaps from the lane.
			if w.sequence > now {
				later[w.sender] = append(later[w.sender], w)
				continue
			}
		}
		tries++
		attempt, keep := branch.CacheContext()
		if err := l.try(attempt, w); err != nil {
			// It stays in the mempool and pays there like any other.
			ctx.Logger().Debug("a liquidation does not work", "err", err)
			w.failed = true
			continue
		}
		keep()
		chosen, size = append(chosen, w.bytes), size-length
		if limited {
			room -= w.gas
		}
		if next := later[w.sender]; len(next) > 0 {
			delete(later, w.sender)
			queue = append(next, queue...)
		}
	}
	return chosen
}

// try runs a transaction as a block would. ctx is a copy that the caller drops
// after an error.
func (l *Lane) try(ctx sdk.Context, w *waiting) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	ctx = ctx.WithTxBytes(w.bytes).WithEventManager(sdk.NewEventManager())
	for _, m := range w.tx.GetMsgs() {
		if v, ok := m.(sdk.HasValidateBasic); ok {
			if err := v.ValidateBasic(); err != nil {
				return err
			}
		}
	}
	ms := ctx.MultiStore()
	// The ante handler sets the transaction's gas limit.
	if ctx, err = l.Ante(ctx, w.tx, false); err != nil {
		return err
	}
	ctx = ctx.WithMultiStore(ms)
	for _, m := range w.tx.GetMsgs() {
		handler := l.Handler(m)
		if handler == nil {
			return errorsmod.Wrap(sdkerrors.ErrUnknownRequest, sdk.MsgTypeURL(m))
		}
		res, err := handler(ctx, m)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(res.Events, func(e abci.Event) bool { return strings.HasSuffix(e.Type, eventLiquidated) }) {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "nothing was sold")
		}
	}
	return nil
}
