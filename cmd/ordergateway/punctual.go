package main

import (
	"context"
	"errors"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	query "github.com/cosmos/cosmos-sdk/types/query"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// This part of the audit asks whether a gateway was as quick as it promised,
// and whether it kept the order. It counts only blocks in which the gateway
// could have done better. What cannot be read back leaves the answer open,
// because an honest gateway must never be convicted by a gap in somebody's node.

// errUnsure is something that the auditor's node does not have.
type errUnsure struct{ why string }

func (e errUnsure) Error() string { return e.why }

func unsure(format string, args ...any) error { return errUnsure{fmt.Sprintf(format, args...)} }

// block returns a block that every audit of the same chain sees.
func (a auditor) block(ctx context.Context, height int64) (*block, error) {
	if b := a.blocks[height]; b != nil {
		return b, nil
	}
	b, err := a.node.block(ctx, height)
	if err != nil {
		return nil, unsure("the node does not show block %d: %v", height, err)
	}
	a.blocks[height] = b
	return b, nil
}

// room is the most that a block can have. Zero is no limit.
type room struct{ bytes, gas int64 }

func (a auditor) room(ctx context.Context) (room, error) {
	res, err := a.node.params.Params(ctx, &consensustypes.QueryParamsRequest{})
	if err != nil || res.Params == nil || res.Params.Block == nil {
		return room{}, unsure("the node does not say how large a block can be: %v", err)
	}
	return room{max(res.Params.Block.MaxBytes, 0), max(res.Params.Block.MaxGas, 0)}, nil
}

// crowded means that a transaction may have had to wait. A proposer counts the
// gas that is asked for and not what is used.
func (r room) crowded(b *block) bool {
	var bytes, gas int64
	for _, tx := range b.txs {
		_, asks := contents(tx)
		bytes += int64(len(tx))
		gas += int64(min(asks, 1<<40))
	}
	return r.bytes > 0 && 2*bytes > r.bytes || r.gas > 0 && 2*gas > r.gas
}

// punctual compares the block in which the chain first had a request with the
// one that the receipt promises.
func (a auditor) punctual(ctx context.Context, head clock, c *audited, logged map[string]uint64, add adder) error {
	switch p := c.promise; {
	case p != nil && p.Height > head.height:
		add(c.signed, foundUnknown, false, "the promise starts at height %d, and the node is at %d", p.Height, head.height)
		return nil
	// The members of a committee give their positions without one.
	case p == nil && c.received != nil && c.opened == 0 && c.lost == "" && !(a.rules.Certified && c.signed.Queue == entry.Queue_QUEUE_REGULAR):
		add(c.signed, foundUnproven, false, "no receipt promises a block, so nothing shows a delay")
		return nil
	}
	broken, detail, err := a.late(ctx, head, c, logged)
	open := errUnsure{}
	if err != nil && !errors.As(err, &open) {
		return err
	}
	proof := broken && !c.unasked
	if c.unasked && broken {
		detail += ". The gateway does not say whether it signed a reason"
	}
	switch {
	case c.lost != "":
		if err != nil {
			detail = "whether the promise was kept is not known: " + open.why
		} else if c.promise == nil {
			detail = "no receipt promises a block"
		} else if !broken {
			detail = fmt.Sprintf("the promise was for block %d", c.promise.ByHeight)
		}
		add(c.signed, foundDropped, proof, "%s. %s%s", c.lost, detail, excuse(c.said))
	case err != nil:
		add(c.signed, foundUnknown, false, "it was not on the chain at height %d as promised, and it is open why: %s", c.promise.ByHeight, open.why)
	case broken:
		add(c.signed, foundLate, proof, "%s%s", detail, excuse(c.said))
	case detail != "":
		add(c.signed, foundLate, false, "%s", detail)
	default:
		return a.idle(ctx, head, c, add)
	}
	return nil
}

// late follows the blocks from the receipt on. broken means that the promised
// number of them passed without the request though nothing was in its way. A
// detail alone means that only the gateway's word explains the delay.
func (a auditor) late(ctx context.Context, head clock, c *audited, logged map[string]uint64) (broken bool, detail string, err error) {
	p := c.promise
	if p == nil {
		return false, "", nil
	}
	first := c.opened
	for _, h := range []int64{c.put, c.refused} {
		if h > 0 && (first == 0 || h < first) {
			first = h
		}
	}
	most := p.ByHeight - p.Height
	if first > 0 && first <= p.ByHeight || head.height-p.Height < most {
		return false, "", nil
	}
	limits, err := a.room(ctx)
	if err != nil {
		return false, "", err
	}
	var holdings []*holding
	if c.signed.Queue == entry.Queue_QUEUE_REGULAR {
		if holdings, err = a.holdings(ctx, c, logged); err != nil {
			return false, "", err
		}
	}
	aside := false
	var spent int64
	for h := p.Height + 1; h <= head.height && h != first; h++ {
		b, err := a.block(ctx, h)
		if err != nil {
			return false, "", err
		}
		if b.passed(c.signed.Deadline) {
			return false, "", nil
		}
		if came, err := a.came(ctx, b, c); err != nil {
			return false, "", err
		} else if came {
			if h <= p.ByHeight {
				return false, "", nil
			}
			break
		}
		// What stepped aside has a promise of its own from there on.
		if s := c.aside; s != nil && !aside && s.ByHeight > 0 && s.Height < h {
			aside, spent, most = true, 0, s.ByHeight-s.Height
		}
		if limits.crowded(b) {
			continue
		}
		switch excused, over, err := a.blocked(ctx, c, holdings, p.HoldBlocks, h); {
		case err != nil:
			return false, "", err
		case over:
			return false, "", nil
		case excused && c.signed.Kind == entry.KindCancel:
			spent = 0
			continue
		case excused:
			continue
		}
		if spent++; spent >= most {
			return true, fmt.Sprintf("the chain did not have it in block %d, when %d blocks with room for it had passed since height %d and the promise was over", h, most, h-spent), nil
		}
	}
	if aside {
		return false, fmt.Sprintf("the gateway says that the chain would have refused it at height %d (%s), and nothing on the chain shows that before the promised block %d", c.aside.Height, c.aside.Reason, p.ByHeight), nil
	}
	return false, "", nil
}

// came reports whether a block shows that the request was brought: the chain
// took it, or refused it for what it is. A transaction that failed because of
// its sender counts for nothing.
func (a auditor) came(ctx context.Context, b *block, c *audited) (bool, error) {
	for _, tx := range b.txs {
		hash := hashOf(tx)
		messages, _ := contents(tx)
		if !a.carries(result{messages: messages}, hash, c.signed) {
			continue
		}
		r, err := a.node.find(ctx, hash)
		if err != nil {
			return false, err
		}
		if r == nil {
			return false, unsure("the node's index does not have transaction %s of block %d", hash, b.height)
		}
		if r.code == 0 || !relayAtFault(c.signed, *r) {
			if r.code != 0 && c.refused == 0 {
				c.refused = b.height
			}
			return true, nil
		}
	}
	return false, nil
}

// blocked reports whether something that the chain shows kept a request out of
// a block. over means that nobody could bring it any more.
func (a auditor) blocked(ctx context.Context, c *audited, holdings []*holding, most, height int64) (excused, over bool, err error) {
	if c.signed.Kind == entry.KindCancel {
		return a.unable(ctx, c.signed, height-1)
	}
	for _, x := range holdings {
		keeps, err := x.keeps(ctx, a.node, height, most)
		if err != nil || keeps {
			return keeps, false, err
		}
	}
	return false, false, nil
}

// unable reports whether an account could not send its cancel after a block:
// an earlier transaction was missing, or money for the fee.
func (a auditor) unable(ctx context.Context, q entry.Signed, height int64) (unable, over bool, err error) {
	ctx = at(ctx, height)
	who, err := a.node.account(ctx, q.Signer)
	if err != nil || who.height != height {
		return false, false, unsure("the node does not have the account at height %d: %v", height, err)
	}
	if who.sequence != q.Sequence {
		return who.sequence < q.Sequence, who.sequence > q.Sequence, nil
	}
	var raw txtypes.TxRaw
	var auth txtypes.AuthInfo
	if err := errors.Join(raw.Unmarshal(q.Request.Cancel.Tx), auth.Unmarshal(raw.AuthInfoBytes)); err != nil {
		return false, false, err
	}
	for _, fee := range auth.Fee.Amount {
		res, err := a.node.bank.SpendableBalanceByDenom(ctx, &banktypes.QuerySpendableBalanceByDenomRequest{Address: q.Signer, Denom: fee.Denom})
		if err != nil || res.Balance == nil {
			return false, false, unsure("the node does not have the balance at height %d: %v", height, err)
		}
		if res.Balance.Amount.LT(fee.Amount) {
			return true, false, nil
		}
	}
	return false, false, nil
}

// holding is a settlement that was on the topic without a result.
type holding struct {
	terms entry.SettleTerms
	// from and to are the blocks in which it came and ended. A to of zero is
	// open.
	from, to int64
	// read is the last state that was looked at, and used counts the blocks in
	// which it was neither the market's owner nor its clock that kept it.
	read, used int64
}

// keeps reports whether the settlement kept the queue out of a block. The queue
// waits for it for a number of blocks, and as long as the market is what keeps
// it.
func (x *holding) keeps(ctx context.Context, n *node, height, most int64) (bool, error) {
	// The next transaction can be a block behind the result.
	if height <= x.from || x.to > 0 && height > x.to+1 {
		return false, nil
	}
	if height-x.from <= most+1 {
		return true, nil
	}
	waits := false
	for x.read < height-1 {
		var err error
		if waits, err = n.waits(ctx, x.terms, x.read+1); err != nil {
			return false, unsure("the node does not have the market at height %d: %v", x.read+1, err)
		}
		if x.read++; !waits {
			x.used++
		}
	}
	return waits || x.used <= most+1, nil
}

// holdings lists the settlements that can have kept a request waiting: those
// that were open after its receipt and are ahead of it.
func (a auditor) holdings(ctx context.Context, c *audited, logged map[string]uint64) (out []*holding, err error) {
	since := c.promise.Height
	open := map[string]bool{}
	page := &query.PageRequest{}
	for {
		res, err := a.node.topics.Commands(ctx, &topics.QueryCommandsRequest{Topic: a.topic, State: topics.CommandState_COMMAND_STATE_PENDING, Pagination: page})
		if err != nil {
			return nil, err
		}
		for _, k := range res.Commands {
			open[k.CommandId] = true
		}
		if res.Pagination == nil || len(res.Pagination.NextKey) == 0 {
			break
		}
		page = &query.PageRequest{Key: res.Pagination.NextKey}
	}
	// Whatever ended after the receipt has its result behind it.
	after, err := a.before(ctx, since)
	if err != nil {
		return nil, err
	}
	for {
		res, err := a.node.topics.Entries(ctx, &topics.QueryEntriesRequest{Topic: a.topic, After: after})
		if err != nil {
			return nil, err
		}
		if res.Gap {
			return nil, unsure("the topic no longer has its entries from height %d on", since)
		}
		for _, e := range res.Entries {
			if e.Kind == topics.EntryKind_ENTRY_KIND_RESULT {
				open[e.CommandId] = true
			}
		}
		if len(res.Entries) == 0 {
			break
		}
		after = res.Cursor
	}
	for id := range open {
		position, mine := logged[id]
		// Another gateway's settlement is ahead only in a shared queue.
		if id == c.signed.DigestHex() || mine && c.received != nil && position > c.received.Sequence || !mine && c.rank.order == "gateway" {
			continue
		}
		k, _, err := a.node.command(ctx, a.topic, id)
		if err != nil {
			return nil, err
		}
		var body market.SettleCommand
		if k == nil || k.Handler != expected.HandlerSettleBatch || pledgeway.DecodeCanonical(k.Body, &body) != nil || body.Market != a.rules.Market {
			continue
		}
		from, err := a.entered(ctx, k.Sequence)
		if err != nil {
			return nil, err
		}
		out = append(out, &holding{terms: entry.SettleTerms{Market: body.Market, Number: body.Number, Digest: body.Digest}, from: from, to: k.ResolvedHeight, read: from})
	}
	return out, nil
}

// entered is the block in which the topic got an entry.
func (a auditor) entered(ctx context.Context, sequence uint64) (int64, error) {
	res, err := a.node.topics.Entries(ctx, &topics.QueryEntriesRequest{Topic: a.topic, After: sequence - 1, Limit: 1})
	if err != nil {
		return 0, err
	}
	if res.Gap || len(res.Entries) == 0 {
		return 0, unsure("the topic no longer has entry %d", sequence)
	}
	return res.Entries[0].Height, nil
}

// before is the last entry of the topic up to a height.
func (a auditor) before(ctx context.Context, height int64) (uint64, error) {
	res, err := a.node.topics.Topic(ctx, &topics.QueryTopicRequest{Id: a.topic})
	if err != nil {
		return 0, err
	}
	low, high := res.Topic.FirstSequence, res.Topic.NextSequence
	for low < high {
		middle := low + (high-low)/2
		at, err := a.entered(ctx, middle)
		if err != nil {
			return 0, err
		}
		if at <= height {
			low = middle + 1
		} else {
			high = middle
		}
	}
	return max(low, 1) - 1, nil
}

// idleBlocks is how far back a settlement on the topic is followed.
const idleBlocks = 10_000

// idle looks for a settlement on the topic that the next block could have
// taken, and that nobody executed. Every executor of the topic can, and a
// transfer in it can fail, so this proves nothing.
func (a auditor) idle(ctx context.Context, head clock, c *audited, add adder) error {
	if c.put == 0 || c.promise == nil {
		return nil
	}
	most, end := c.promise.ByHeight-c.promise.Height, c.opened
	if end == 0 {
		end = head.height + 1
	}
	if end-c.put <= most {
		return nil
	}
	var ready int64
	for h := c.put; h < min(end-1, c.put+idleBlocks); h++ {
		agrees, open, err := a.node.batch(ctx, c.signed.Request.Settle.Terms, h)
		if err != nil {
			add(c.signed, foundUnknown, false, "it waited on the topic from height %d to %d, and the node does not have the market at height %d", c.put, end, h)
			return nil
		}
		if ready++; !agrees || !open {
			ready = 0
		}
		if ready > most {
			add(c.signed, foundLate, false, "it was on the topic at height %d, the book gave its result for %d blocks, and nobody executed it", h, ready)
			return nil
		}
	}
	return nil
}

// overtaken reports a request that the chain has before one that is ahead of
// it in the queue.
func (a auditor) overtaken(ctx context.Context, first, late *audited, add adder) error {
	if first.signed.Queue != late.signed.Queue || first.rank.order != late.rank.order || first.rank.at >= late.rank.at ||
		late.signed.Queue == entry.Queue_QUEUE_CANCEL || late.opened == 0 || first.opened > 0 && first.opened < late.opened {
		return nil
	}
	// The first one has a finding of its own that says why it is not known.
	if first.opened == 0 && first.sought < late.opened {
		return nil
	}
	b, err := a.block(ctx, late.opened)
	if err != nil {
		add(late.signed, foundUnknown, false, "whether it overtook position %d: %v", first.rank.at, err)
		return nil
	}
	if first.opened == late.opened {
		x, err := a.place(ctx, b, first)
		y, bad := a.place(ctx, b, late)
		if err = errors.Join(err, bad); err != nil {
			add(late.signed, foundUnknown, false, "whether it overtook position %d: %v", first.rank.at, err)
			return nil
		}
		if x <= y {
			return nil
		}
	}
	why := ""
	proof := late.said != nil && late.said.TxHash != "" && !first.unasked
	switch s := first.aside; {
	case b.passed(first.signed.Deadline), first.refused > 0 && first.refused <= late.opened:
		return nil
	case first.opened == 0 && first.said != nil && first.said.State == entry.State_STATE_REFUSED && first.said.TxHash == "":
		return nil
	case s != nil && s.Height <= late.opened && (s.ByHeight == 0 || first.refused > 0 && first.refused <= s.ByHeight):
		if !command(first.signed) {
			return nil
		}
		// It could have ended if the queue had waited.
		if agrees, _, err := a.node.batch(ctx, first.signed.Request.Settle.Terms, s.Height); err != nil || !agrees {
			return nil
		}
		why, proof = fmt.Sprintf(". The gateway let go of the settlement at height %d, when the book still gave its result", s.Height), false
	case s != nil && s.Height <= late.opened:
		why, proof = fmt.Sprintf(". The gateway says that the chain would have refused the first one at height %d: %s", s.Height, s.Reason), false
	}
	came := "is not on the chain"
	if first.opened > 0 {
		came = fmt.Sprintf("came at height %d", first.opened)
	}
	if first.opened == late.opened {
		came = "came behind it in the same block"
	}
	add(late.signed, foundOvertaken, proof, "position %d is at height %d, and position %d %s%s", late.rank.at, late.opened, first.rank.at, came, why)
	return nil
}

// place is where a block did what a request asks: the index of the transaction
// and of the message in it. The chain runs both in this order.
func (a auditor) place(ctx context.Context, b *block, c *audited) (int, error) {
	const most = 1 << 20
	for i, tx := range b.txs {
		messages, _ := contents(tx)
		for j, m := range messages {
			one := result{messages: []sdk.Msg{m}}
			if !a.carries(one, "", c.signed) {
				continue
			}
			r, err := a.node.find(ctx, hashOf(tx))
			if err != nil {
				return 0, err
			}
			if r == nil {
				return 0, unsure("the node's index does not have transaction %s", hashOf(tx))
			}
			if r.code == 0 {
				return i*most + j, nil
			}
		}
	}
	return 0, unsure("block %d does not show the request", b.height)
}
