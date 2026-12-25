// Package lane lets liquidations into a block that is otherwise full.
//
// Blocks take transactions in the order in which they came, so whoever fills
// them during a fall in prices delays the liquidation of a position that is
// about to cost others money. A proposer therefore puts liquidations first, up
// to a share of the block. It is the proposer's choice: no validator checks it.
//
// A proposer runs waiting liquidations on a copy of the state, the best paid
// first, and its number of tries is bounded. So that nobody can use them up for
// nothing, a try is paid: a transaction that pays its fee and then sells
// nothing goes into the block as well, where the fee is taken. To keep out a
// liquidation that pays the usual price for a try's part of the block, somebody
// has to pay that price for the whole block.
package lane

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"math"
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
	// one in Share. What was tried and sold nothing is not part of it.
	Share = 4
	// MaxWaiting is how many liquidations of one payer a node remembers, and
	// MaxTxBytes how large each can be.
	MaxWaiting = 256
	MaxTxBytes = 16 << 10
	// MaxTries and MaxTime bound what a proposer runs to choose. The time is
	// checked between two transactions.
	MaxTries = 128
	MaxTime  = 200 * time.Millisecond
	// MaxFailures is how many tries in vain one payer gets for a block.
	MaxFailures = 8
	// usualGas stands for the gas of a block without a limit.
	usualGas = 100_000_000
	// usualPlaces is the size of CometBFT's mempool when it is not known.
	usualPlaces = 5000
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
	// Value is what a liquidation that has just run closed.
	Value func(sdk.Context, sdk.Msg, *sdk.Result) (sdk.Coin, error)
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
	// payer pays the fee, which is not always the sender.
	payer    string
	sequence uint64
	// timeout is the last height for it, or zero.
	timeout uint64
	gas     uint64
	fee     *big.Int
	arrival uint64
}

// better orders by the price of what a transaction takes from the block, and
// then by arrival. A try takes at least the gas least.
func (a *waiting) better(b *waiting, least uint64) int {
	left := new(big.Int).Mul(a.fee, new(big.Int).SetUint64(max(b.gas, least)))
	right := new(big.Int).Mul(b.fee, new(big.Int).SetUint64(max(a.gas, least)))
	if c := right.Cmp(left); c != 0 {
		return c
	}
	return cmp.Compare(a.arrival, b.arrival)
}

// Lane remembers the liquidations of this node's mempool. CometBFT hands a
// proposer only the first transactions that fill a block. Nothing here is
// state.
type Lane struct {
	Options

	mu   sync.Mutex
	pool map[[sha256.Size]byte]*waiting
	// payers is how many in pool each payer has.
	payers   map[string]int
	arrivals uint64
	// places and bytes estimate the mempool since the last block.
	places, size int64
	checked      time.Duration
	// trial is a copy of the check state with the liquidations that took a
	// reserved place, so that one position does not fill all of them.
	trial *sdk.Context
	// failures counts the tries in vain for a reserved place.
	failures map[string]int
}

func New(options Options) *Lane {
	return &Lane{Options: options, pool: map[[sha256.Size]byte]*waiting{}, payers: map[string]int{}, failures: map[string]int{}}
}

// read returns a transaction that holds nothing but liquidations, or nil. The
// application may not have checked it yet, and a malformed one can panic.
func (l *Lane) read(bz []byte) (w *waiting) {
	defer func() {
		if recover() != nil {
			w = nil
		}
	}()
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
	payer := paid.FeePayer()
	if granter := paid.FeeGranter(); len(granter) > 0 {
		payer = granter
	}
	// The application has no transactions without a sequence.
	if unordered, ok := tx.(sdk.TxWithUnordered); ok && unordered.GetUnordered() {
		return nil
	}
	timeout, ok := tx.(sdk.TxWithTimeoutHeight)
	if !ok {
		return nil
	}
	return &waiting{
		key: sha256.Sum256(bz), bytes: bz, tx: tx, gas: paid.GetGas(), fee: paid.GetFee().AmountOf(config.BondDenom).BigInt(),
		sender: string(signers[0]), payer: string(payer), sequence: signatures[0].Sequence, timeout: timeout.GetTimeoutHeight(),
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
		} else {
			l.forget(req.Tx)
		}
		return res, err
	}
	if l.scarce(len(req.Tx)) && l.refuses(ctx, req.Tx) {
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

// refuses tells whether a transaction does not get a reserved place.
func (l *Lane) refuses(state func([]byte) sdk.Context, bz []byte) (refused bool) {
	defer func() {
		if recover() != nil {
			refused = true
		}
	}()
	ctx := state(bz)
	if !l.Markets(ctx) {
		return false
	}
	w := l.read(bz)
	if w == nil || l.checked >= MaxCheckTime || l.failures[w.payer] >= MaxFailures {
		return true
	}
	began := time.Now()
	defer func() { l.checked += time.Since(began) }()
	if l.trial == nil {
		branch, _ := ctx.CacheContext()
		branch = branch.WithBlockHeight(ctx.BlockHeight() + 1)
		l.trial = &branch
	}
	attempt, keep := l.trial.CacheContext()
	paid, _, err := l.try(attempt, w)
	if err == nil {
		keep()
		return false
	}
	// Without a valid signature it says nothing about the payer.
	if paid {
		l.failures[w.payer]++
	}
	return true
}

// remember keeps what the mempool keeps, so that liquidations that cannot be
// tried yet do not push out others.
func (l *Lane) remember(w *waiting) {
	places := l.Places
	if places <= 0 {
		places = usualPlaces
	}
	if _, ok := l.pool[w.key]; ok || int64(len(l.pool)) >= places || l.payers[w.payer] >= MaxWaiting {
		return
	}
	l.arrivals++
	w.arrival = l.arrivals
	l.pool[w.key] = w
	l.payers[w.payer]++
}

func (l *Lane) forget(bz []byte) {
	if len(l.pool) == 0 {
		return
	}
	if w := l.pool[sha256.Sum256(bz)]; w != nil {
		l.drop(w)
	}
}

func (l *Lane) drop(w *waiting) {
	delete(l.pool, w.key)
	if l.payers[w.payer]--; l.payers[w.payer] == 0 {
		delete(l.payers, w.payer)
	}
}

// Decided forgets the transactions of a block.
func (l *Lane) Decided(txs [][]byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, bz := range txs {
		l.forget(bz)
	}
}

// Committed starts a new count. CometBFT holds its mempool during the commit
// and then checks again what is left in it.
func (l *Lane) Committed() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.places, l.size, l.checked, l.trial = 0, 0, 0, nil
	clear(l.failures)
}

// PrepareProposalHandler puts the liquidations that work in front of the other
// transactions, and next fills the block as it always does. Without one, or
// after any error, it gives next the request as it came.
func (l *Lane) PrepareProposalHandler(next sdk.PrepareProposalHandler) sdk.PrepareProposalHandler {
	return func(ctx sdk.Context, req *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
		if res := l.prepare(ctx, req, next); res != nil {
			return res, nil
		}
		return next(ctx, req)
	}
}

func (l *Lane) prepare(ctx sdk.Context, req *abci.RequestPrepareProposal, next sdk.PrepareProposalHandler) (res *abci.ResponsePrepareProposal) {
	defer func() {
		if r := recover(); r != nil {
			ctx.Logger().Error("proposing a block without a lane", "height", req.Height, "err", r)
			res = nil
		}
	}()
	first := l.choose(ctx, req.MaxTxBytes)
	if len(first) == 0 {
		return nil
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
	res, err := next(ctx, &all)
	if err != nil {
		ctx.Logger().Error("proposing a block without a lane", "height", req.Height, "err", err)
		return nil
	}
	return res
}

// room is what is left of a block or of a part of it.
type room struct {
	gas   uint64
	bytes int64
}

func (r room) fits(o room) bool { return o.gas <= r.gas && o.bytes <= r.bytes }

func (r room) less(o room) room { return room{r.gas - o.gas, r.bytes - o.bytes} }

// tried is a transaction that has paid its fee on the copy of the state.
type tried struct {
	*waiting
	size room
	// value is what it closed. It is empty when it sold nothing.
	value sdk.Coins
	taken bool
}

// choose tries liquidations one after the other on a copy of the state and
// returns those for the front of the block, in an order that keeps each
// sender's sequence.
func (l *Lane) choose(ctx sdk.Context, maxBytes int64) [][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pool) == 0 || !l.Markets(ctx) {
		return nil
	}
	began := time.Now()
	block, share, least := room{math.MaxUint64, maxBytes}, room{math.MaxUint64, maxBytes / Share}, uint64(usualGas/MaxTries)
	if b := ctx.ConsensusParams().Block; b != nil && b.MaxGas > 0 {
		block.gas, share.gas, least = uint64(b.MaxGas), uint64(b.MaxGas)/Share, uint64(b.MaxGas)/MaxTries
	}
	order := func(a, b *waiting) int { return a.better(b, least) }
	branch, _ := ctx.CacheContext()

	// What waits for something else of its sender costs no try. It can be a
	// bid that nobody will ever pay.
	var queue []*waiting
	sequences, later := map[string]uint64{}, map[string][]*waiting{}
	for _, w := range l.pool {
		now, ok := sequences[w.sender]
		if !ok {
			now = l.Sequence(branch, sdk.AccAddress(w.sender))
			sequences[w.sender] = now
		}
		switch {
		case w.sequence < now || w.timeout > 0 && w.timeout < uint64(ctx.BlockHeight()):
			l.drop(w)
		case w.sequence > now:
			later[w.sender] = append(later[w.sender], w)
		default:
			queue = append(queue, w)
		}
	}
	slices.SortFunc(queue, order)

	var all []*tried
	failures := map[string]int{}
	for tries := 0; len(queue) > 0 && tries < MaxTries && time.Since(began) < MaxTime; {
		w := queue[0]
		queue = queue[1:]
		size := room{w.gas, cmttypes.ComputeProtoSizeForTxs([]cmttypes.Tx{w.bytes})}
		if !share.fits(size) || !block.fits(size) || failures[w.payer] >= MaxFailures {
			continue
		}
		tries++
		attempt, keep := branch.CacheContext()
		paid, value, err := l.try(attempt, w)
		if err != nil {
			ctx.Logger().Debug("a liquidation does not work", "err", err)
			failures[w.payer]++
		}
		if !paid {
			continue
		}
		keep()
		block = block.less(size)
		all = append(all, &tried{waiting: w, size: size, value: value})
		// The next one of the sender is tried at its own price.
		for _, o := range later[w.sender] {
			if o.sequence == w.sequence+1 {
				i, _ := slices.BinarySearchFunc(queue, o, order)
				queue = slices.Insert(queue, i, o)
			}
		}
	}
	return pick(all, share)
}

// pick leaves out liquidations that worked when they do not all fit into the
// share. The largest stay. Values in different coins do not compare, so the
// coins take turns.
func pick(all []*tried, share room) (chosen [][]byte) {
	values := map[string][]*tried{}
	for _, t := range all {
		for _, c := range t.value {
			values[c.Denom] = append(values[c.Denom], t)
		}
	}
	for denom, list := range values {
		slices.SortStableFunc(list, func(a, b *tried) int { return b.value.AmountOf(denom).BigInt().Cmp(a.value.AmountOf(denom).BigInt()) })
	}
	denoms := slices.Sorted(maps.Keys(values))
	for turn := range all {
		for _, denom := range denoms {
			if turn < len(values[denom]) {
				share = take(all, values[denom][turn], share)
			}
		}
	}
	missing := map[string]bool{}
	for _, t := range all {
		if missing[t.sender] {
			continue
		}
		if !t.taken && !t.value.Empty() {
			missing[t.sender] = true
			continue
		}
		chosen = append(chosen, t.bytes)
	}
	return chosen
}

// take gives one its room, together with those that its sender sent before.
func take(all []*tried, last *tried, share room) room {
	var group []*tried
	left := share
	for _, t := range all {
		if t.sender != last.sender || t.sequence > last.sequence || t.taken || t.value.Empty() {
			continue
		}
		if !left.fits(t.size) {
			return share
		}
		left, group = left.less(t.size), append(group, t)
	}
	for _, t := range group {
		t.taken = true
	}
	return left
}

// try runs a transaction as a block would. ctx is a copy: once the fee is paid
// it is for the caller to keep, also when the messages fail.
func (l *Lane) try(ctx sdk.Context, w *waiting) (paid bool, value sdk.Coins, err error) {
	defer func() {
		if r := recover(); r != nil {
			value, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	ctx = ctx.WithTxBytes(w.bytes).WithEventManager(sdk.NewEventManager())
	for _, m := range w.tx.GetMsgs() {
		if v, ok := m.(sdk.HasValidateBasic); ok {
			if err := v.ValidateBasic(); err != nil {
				return false, nil, err
			}
		}
	}
	ms := ctx.MultiStore()
	// The ante handler sets the transaction's gas limit.
	if ctx, err = l.Ante(ctx, w.tx, false); err != nil {
		return false, nil, err
	}
	paid = true
	ctx, keep := ctx.WithMultiStore(ms).CacheContext()
	for _, m := range w.tx.GetMsgs() {
		handler := l.Handler(m)
		if handler == nil {
			return paid, nil, errorsmod.Wrap(sdkerrors.ErrUnknownRequest, sdk.MsgTypeURL(m))
		}
		res, err := handler(ctx, m)
		if err != nil {
			return paid, nil, err
		}
		if !slices.ContainsFunc(res.Events, func(e abci.Event) bool { return strings.HasSuffix(e.Type, eventLiquidated) }) {
			return paid, nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "nothing was sold")
		}
		closed, err := l.Value(ctx, m, res)
		if err != nil {
			return paid, nil, err
		}
		value = value.Add(closed)
	}
	if value.Empty() {
		return paid, nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "nothing of value was sold")
	}
	keep()
	return paid, value, nil
}
