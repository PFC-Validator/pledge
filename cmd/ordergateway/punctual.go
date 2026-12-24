package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"

	"github.com/terra-money/core/v2/cmd/ordergateway/admission"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
)

// This part of the audit asks whether a gateway was as quick as it promised,
// and whether it kept the order. A broken promise is proved only when nothing
// else can have been the reason, by the receipt and by the blocks and states at
// the heights that it is about. All else is left open and listed, because an
// honest gateway must never be convicted.

// errUnsure is something that the auditor's node does not have. It says what
// would settle the question.
type errUnsure struct{ why string }

func (e errUnsure) Error() string { return e.why }

func unsure(needs, format string, args ...any) error {
	return errUnsure{fmt.Sprintf(format, args...) + ". To settle it: " + needs}
}

// block returns a block that every audit of the same chain sees.
func (a auditor) block(ctx context.Context, height int64) (*block, error) {
	if b := a.blocks[height]; b != nil {
		return b, nil
	}
	b, err := a.node.block(ctx, height)
	if err != nil {
		return nil, unsure(fmt.Sprintf("a node that keeps block %d", height), "the node does not show block %d: %v", height, err)
	}
	a.blocks[height] = b
	return b, nil
}

// use measures a block by the limits that it had, and not by today's.
func (a auditor) use(ctx context.Context, b *block) (full, error) {
	if len(b.txs) == 0 {
		return full{Height: b.height}, nil
	}
	limits, ok := a.rooms[b.height]
	if !ok {
		var err error
		if b.height < 2 {
			err = errors.New("no state is older")
		} else {
			limits, err = a.node.room(ctx, b.height-1)
		}
		if err != nil {
			return full{}, unsure(fmt.Sprintf("a node with the state of height %d", b.height-1), "the node does not say how large block %d could be: %v", b.height, err)
		}
		a.rooms[b.height] = limits
	}
	return use(b, limits), nil
}

// punctual compares the block in which the chain first had a request with the
// one that the receipt promises.
func (a auditor) punctual(ctx context.Context, head clock, c *audited, add adder) error {
	p := c.promise
	if a.promised(ctx, head, c, add) {
		p = nil
	}
	switch {
	case c.promise != nil && p == nil:
		if c.lost != "" {
			add(c.signed, foundDropped, false, "%s%s", c.lost, reason(c.said))
		}
		return nil
	case p != nil && p.Height > head.height:
		add(c.signed, foundUnknown, false, "the promise starts at height %d, and the node is at %d. To settle it: a node that is at least at %d", p.Height, head.height, p.ByHeight)
		return nil
	// The members of a committee give their positions without one.
	case p == nil && c.received != nil && c.opened == 0 && c.lost == "" && !(a.rules.Certified && c.signed.Queue == entry.Queue_QUEUE_REGULAR):
		add(c.signed, foundUnproven, false, "no receipt promises a block, so nothing shows a delay")
		return nil
	}
	broken, detail, err := a.late(ctx, head, c)
	open := errUnsure{}
	if err != nil && !errors.As(err, &open) {
		return err
	}
	proof := broken && a.omitted(ctx, c)
	if c.unasked && broken {
		detail += ". To settle it: the receipts that the gateway has for the request, because one could give a reason"
	}
	switch {
	case c.lost != "":
		switch {
		case err != nil:
			detail = "Whether the promise was kept is not known: " + open.why
		case p == nil:
			detail = "No receipt promises a block"
		case detail == "":
			detail = fmt.Sprintf("The promise was for block %d", p.ByHeight)
		}
		add(c.signed, foundDropped, proof, "%s. %s%s", c.lost, detail, reason(c.said))
	case err != nil:
		add(c.signed, foundUnknown, false, "it was not on the chain at height %d as promised, and it is open why: %s", p.ByHeight, open.why)
	case detail != "":
		add(c.signed, foundLate, proof, "%s%s", detail, reason(c.said))
	default:
		return a.idle(ctx, head, c, add)
	}
	return nil
}

// promised looks at the promise itself. malformed means that it says nothing: it
// ends before it starts, or starts after it was signed, which an honest gateway
// never does because the time that it signs is not before the block it has seen.
func (a auditor) promised(ctx context.Context, head clock, c *audited, add adder) (malformed bool) {
	for _, r := range c.receipts {
		var from, by int64
		if p := r.Promise(); p != nil {
			from, by = p.Height, p.ByHeight
		} else if s := r.SteppedAside; s != nil {
			from, by = s.Height, cmp.Or(s.ByHeight, s.Height)
		}
		if from == 0 {
			continue
		}
		wrong := ""
		if by < from {
			wrong = fmt.Sprintf("the promise is from height %d to %d", from, by)
		} else {
			// The blocks after the last one are not older than it.
			start := head
			if from < head.height {
				b, err := a.block(ctx, from)
				if err != nil {
					a.note(excuse{Request: c.signed.Key(), Kind: excusedUnknown, From: from, To: by, Blocks: by - from, Detail: "whether the promise starts when it was made: " + err.Error()})
					continue
				}
				start = b.clock
			}
			if start.unix*1000 > r.UnixMs {
				wrong = fmt.Sprintf("the promise starts at height %d, and block %d is from %s, after the receipt", from, start.height, time.Unix(start.unix, 0).UTC().Format(time.RFC3339))
			}
		}
		if wrong != "" {
			malformed = malformed || r.SteppedAside == nil
			add(c.signed, foundMalformed, true, "%s", wrong)
		}
	}
	p, latest := c.promise, c.signed.Latest
	switch {
	case p == nil:
	case p.Latest > 0 && p.ByHeight > p.Latest:
		add(c.signed, foundFar, true, "the receipt promises block %d, and says itself that the client takes %d at the latest", p.ByHeight, p.Latest)
	case latest > 0 && p.Latest != latest:
		add(c.signed, foundFar, false, "the client takes block %d at the latest, and the receipt promises %d and says %d. A client has to refuse such a receipt at once", latest, p.ByHeight, p.Latest)
	case p.ByHeight-p.Height > a.far:
		add(c.signed, foundFar, false, "the promise is for a block %d blocks away, and more than %d are worth nothing", p.ByHeight-p.Height, a.far)
	}
	return malformed
}

// late follows the blocks from the receipt on. broken means that the promised
// number of them passed without the request, though each had room for it and the
// chain would have taken it. A detail alone means that the promised block came
// first, and that there is an excuse for it.
func (a auditor) late(ctx context.Context, head clock, c *audited) (broken bool, detail string, err error) {
	p := c.promise
	if p == nil {
		return false, "", nil
	}
	first := c.came()
	if first > 0 && first <= p.ByHeight {
		return false, "", a.held(ctx, c, first)
	}
	if head.height < p.ByHeight {
		return false, "", nil
	}
	if err := a.held(ctx, c, p.ByHeight); err != nil {
		return false, "", err
	}
	excuses := ledger{request: c.signed.Key()}
	most, spent, aside := p.ByHeight-p.Height, int64(0), false
	h, came := p.Height+1, false
	for ; h <= head.height && h != first; h++ {
		b, err := a.block(ctx, h)
		if err != nil {
			return false, "", err
		}
		if b.passed(c.signed.Deadline) {
			break
		}
		if came, err = a.came(ctx, b, c); err != nil {
			return false, "", err
		} else if came {
			break
		}
		// What stepped aside has a promise of its own from there on.
		if s := c.aside; s != nil && !aside && s.ByHeight > 0 && s.Height < h {
			aside, spent, most = true, 0, s.ByHeight-s.Height
		}
		f, err := a.use(ctx, b)
		if err != nil {
			return false, "", err
		}
		if f.crowded(c.signed) {
			e := excuses.of(excusedFull, h, "")
			e.Full = append(e.Full, f)
			continue
		}
		if c.signed.Kind == entry.KindCancel {
			why, over, err := a.unable(ctx, c.signed, h-1)
			if err != nil {
				return false, "", err
			}
			if over {
				break
			}
			if why != "" {
				excuses.of(excusedAccount, h, why)
				spent = 0
				continue
			}
		}
		if spent++; spent < most {
			continue
		}
		// Somebody can have brought it in a way that this program does not see
		// in a block.
		has, err := a.node.has(ctx, a.topic, c.signed, h)
		if err != nil {
			return false, "", unsure(fmt.Sprintf("a node with the state of height %d", h), "the node does not say whether the chain had it at height %d: %v", h, err)
		}
		if has {
			break
		}
		return true, fmt.Sprintf("the chain did not have it in block %d, when %d blocks with room for it had passed since height %d and the promise was over", h, most, p.Height), nil
	}
	if came && h <= p.ByHeight {
		return false, "", nil
	}
	if aside {
		e := excuses.of(excusedAside, c.aside.Height, c.aside.Reason)
		e.To, e.Blocks = c.aside.ByHeight, c.aside.ByHeight-c.aside.Height
	}
	if len(excuses.all) == 0 {
		return false, "", nil
	}
	detail = fmt.Sprintf("it was not on the chain in the promised block %d", p.ByHeight)
	switch {
	case first > 0 || came:
		detail += fmt.Sprintf(" and came in %d", h)
	default:
		detail += fmt.Sprintf(" nor by height %d", h-1)
	}
	for _, e := range excuses.all {
		// What stepped aside is listed with what the chain shows of it.
		if e.Kind != excusedAside {
			a.note(e)
		}
		detail += "; " + e.String()
	}
	return false, detail + ". These excuses prove nothing, and the gateway could have made them", nil
}

// came reports whether a block shows that the request was brought: the chain
// took it, or refused it for what it is. A transaction that failed because of
// its sender counts for nothing.
func (a auditor) came(ctx context.Context, b *block, c *audited) (bool, error) {
	for _, tx := range b.txs {
		hash := hashOf(tx)
		if !a.carries(result{messages: contents(tx).messages}, hash, c.signed) {
			continue
		}
		r, err := a.node.find(ctx, hash)
		if err != nil {
			return false, err
		}
		if r == nil {
			return false, unsure("a node with a complete index", "the node's index does not have transaction %s of block %d", hash, b.height)
		}
		if r.code == 0 || !relayAtFault(c.signed, *r) {
			if r.code != 0 && (c.refused == 0 || c.refused >= b.height) {
				c.refused, c.refusal = b.height, r.log
			}
			return true, nil
		}
		if !shownAtFault(c.signed, *r) {
			return false, unsure("a node that keeps the reasons of failed transactions", "transaction %s of block %d failed, and the node does not say what for", hash, b.height)
		}
	}
	return false, nil
}

// unable says why an account could not send its cancel after a block: an
// earlier transaction was missing, or money for the fee. over means that the
// cancel can never come any more.
func (a auditor) unable(ctx context.Context, q entry.Signed, height int64) (why string, over bool, err error) {
	needs := fmt.Sprintf("a node with the state of height %d", height)
	ctx = at(ctx, height)
	who, err := a.node.account(ctx, q.Signer)
	if err != nil || who.height != height {
		return "", false, unsure(needs, "the node does not have the account at height %d: %v", height, err)
	}
	if who.sequence > q.Sequence {
		return "", true, nil
	}
	if who.sequence < q.Sequence {
		return "an earlier transaction of the account was missing", false, nil
	}
	var raw txtypes.TxRaw
	var auth txtypes.AuthInfo
	if err := errors.Join(raw.Unmarshal(q.Request.Cancel.Tx), auth.Unmarshal(raw.AuthInfoBytes)); err != nil {
		return "", false, err
	}
	for _, fee := range auth.Fee.Amount {
		res, err := a.node.bank.SpendableBalanceByDenom(ctx, &banktypes.QuerySpendableBalanceByDenomRequest{Address: q.Signer, Denom: fee.Denom})
		if err != nil || res.Balance == nil {
			return "", false, unsure(needs, "the node does not have the balance at height %d: %v", height, err)
		}
		if res.Balance.Amount.LT(fee.Amount) {
			return "the account could not pay the fee", false, nil
		}
	}
	return "", false, nil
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
			add(c.signed, foundUnknown, false, "it waited on the topic from height %d to %d, and the node does not have the market at height %d. To settle it: a node with the state of height %d", c.put, end, h, h)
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
// it in the queue. It is proved when the gateway's own outcomes name both
// transactions and the blocks have them the wrong way round.
func (a auditor) overtaken(ctx context.Context, first, late *audited, add adder) error {
	if first.signed.Queue != late.signed.Queue || first.rank.order != late.rank.order || first.rank.at >= late.rank.at ||
		late.signed.Queue == entry.Queue_QUEUE_CANCEL || late.opened == 0 || first.opened > 0 && first.opened < late.opened {
		return nil
	}
	// The first one has a finding of its own that says why it is not known.
	if first.opened == 0 && first.sought < late.opened {
		return nil
	}
	unknown := func(err error) error {
		add(late.signed, foundUnknown, false, "whether it overtook position %d: %v", first.rank.at, err)
		return nil
	}
	b, err := a.block(ctx, late.opened)
	if err != nil {
		return unknown(err)
	}
	if first.opened == 0 && !command(first.signed) {
		has, err := a.node.has(ctx, a.topic, first.signed, late.opened)
		if err != nil {
			return unknown(unsure(fmt.Sprintf("a node with the state of height %d", late.opened), "%v", err))
		}
		if has {
			return nil
		}
	}
	proof := false
	if first.opened == late.opened {
		x, err := a.place(ctx, b, first)
		y, bad := a.place(ctx, b, late)
		if err = errors.Join(err, bad); err != nil {
			return unknown(err)
		}
		if x <= y {
			return nil
		}
	}
	if first.opened > 0 && late.rank.order == ownOrder && first.aside == nil {
		one, x, ok := a.sent(ctx, first)
		two, y, good := a.sent(ctx, late)
		proof = ok && good && (two < one || two == one && y < x)
	}
	why := ""
	switch s := first.aside; {
	case b.passed(first.signed.Deadline), first.refused > 0 && first.refused < late.opened:
		return nil
	case first.refused == late.opened:
		why = ". The chain refused that one in the same block"
	case first.opened == 0 && first.said != nil && first.said.State == entry.State_STATE_REFUSED && first.said.TxHash == "":
		return nil
	case s != nil && s.Height <= late.opened && first.borne:
		if !command(first.signed) {
			return nil
		}
		// It could have ended if the queue had waited.
		if agrees, _, err := a.node.batch(ctx, first.signed.Request.Settle.Terms, s.Height); err != nil || !agrees {
			return nil
		}
		why = fmt.Sprintf(". After %d blocks at most the queue goes on. The gateway let go of the settlement at height %d, when the book still gave its result", maxHold, s.Height)
	case s != nil && s.Height <= late.opened:
		why = fmt.Sprintf(". The gateway says that the chain would have refused the first one at height %d: %s", s.Height, s.Reason)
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

// positionOf numbers the messages of a block in the order in which the chain
// runs them.
func positionOf(tx, message int) int { return tx<<20 + message }

// place is where a block did what a request asks.
func (a auditor) place(ctx context.Context, b *block, c *audited) (int, error) {
	for i, tx := range b.txs {
		hash := hashOf(tx)
		for j, m := range contents(tx).messages {
			if !a.carries(result{messages: []sdk.Msg{m}}, hash, c.signed) {
				continue
			}
			r, err := a.node.find(ctx, hash)
			if err != nil {
				return 0, err
			}
			if r == nil {
				return 0, unsure("a node with a complete index", "the node's index does not have transaction %s", hash)
			}
			if r.code == 0 {
				return positionOf(i, j), nil
			}
		}
	}
	return 0, unsure("a program that knows all messages of the block", "block %d does not show the request", b.height)
}

// sent is where the transaction that the gateway names has an order. The
// gateway signed that it did what was asked, and the block has the bytes, so it
// takes nobody else's word.
func (a auditor) sent(ctx context.Context, c *audited) (height int64, position int, ok bool) {
	o := c.said
	if o == nil || c.unasked || c.signed.Kind != entry.KindPlace || o.State != entry.State_STATE_ACCEPTED || o.TxHash == "" {
		return 0, 0, false
	}
	b, err := a.block(ctx, o.Height)
	if err != nil {
		return 0, 0, false
	}
	for i, tx := range b.txs {
		hash := hashOf(tx)
		if !strings.EqualFold(hash, o.TxHash) {
			continue
		}
		for j, m := range contents(tx).messages {
			if a.carries(result{messages: []sdk.Msg{m}}, hash, c.signed) {
				return o.Height, positionOf(i, j), true
			}
		}
	}
	return 0, 0, false
}

// omitted reports whether nothing but the gateway can have kept an order from
// the chain between two heights. Each state there would have taken it, and all
// that the blocks have is coins sent between others. It is narrow on purpose:
// anything else can have changed the market inside a block and back again, and
// then an honest gateway failed without a trace in the states.
func (a auditor) omitted(ctx context.Context, c *audited) bool {
	p, q := c.promise, c.signed
	if q.Kind != entry.KindPlace || q.Request.Place.MandateId != "" || !slices.Contains(a.rules.Orders, q.Request.Place.Doc.Type) ||
		c.rank.order != ownOrder || c.unasked || c.aside != nil || c.came() > 0 && c.came() <= p.ByHeight || p.Height < 1 || p.Height >= p.ByHeight {
		return false
	}
	// A refusal in a transaction can be from before the promise.
	if o := c.said; o != nil && (o.RefusedTxHash != "" || o.TxHash != "" && o.Height <= p.ByHeight) {
		return false
	}
	var o market.OrderPayload
	if o.Unmarshal(q.Request.Place.Doc.Payload) != nil {
		return false
	}
	for h := p.Height; h <= p.ByHeight; h++ {
		if why, err := a.node.takes(ctx, o, h); err != nil || why != "" {
			return false
		}
		if h == p.Height {
			continue
		}
		b, err := a.block(ctx, h)
		if err != nil {
			return false
		}
		if f, err := a.use(ctx, b); err != nil || f.crowded(q) {
			return false
		}
		for _, tx := range b.txs {
			if !sendsOnly(tx, q.Signer, o.Market, o.Vault, o.Reservation) {
				return false
			}
		}
	}
	return true
}

// sendsOnly reports whether a transaction does nothing but send coins, and does
// not mention any of these names.
func sendsOnly(tx []byte, names ...string) bool {
	var raw txtypes.TxRaw
	var body txtypes.TxBody
	if raw.Unmarshal(tx) != nil || body.Unmarshal(raw.BodyBytes) != nil || len(body.Messages) == 0 {
		return false
	}
	for _, m := range body.Messages {
		if m.TypeUrl != sdk.MsgTypeURL(&banktypes.MsgSend{}) {
			return false
		}
	}
	return !slices.Contains(names, contents(tx).sender) && !slices.ContainsFunc(names, func(n string) bool { return n != "" && bytes.Contains(tx, []byte(n)) })
}

// steppedAside looks for what a gateway gives as the reason to pass over a
// request, and lists it with what the chain shows. The gateway signs that the
// chain has a refusal already, or will have it by a height.
func (a auditor) steppedAside(ctx context.Context, head clock, c *audited) error {
	s := c.aside
	if s == nil {
		return nil
	}
	from, until := s.Height, max(s.Height, s.ByHeight)
	if c.promise != nil {
		from = min(from, c.promise.Height)
	}
	e := excuse{Request: c.signed.Key(), Kind: excusedAside, From: s.Height, To: until, Blocks: until - s.Height}
	shown, err := a.bearsOut(ctx, head, c, from, until)
	open := errUnsure{}
	switch {
	case errors.As(err, &open):
		e.Kind, shown = excusedUnknown, open.why
	case err != nil:
		return err
	case !c.borne && head.height < until:
		shown = fmt.Sprintf("the node is at height %d, and nothing shows it yet", head.height)
	case !c.borne:
		e.Kind = excusedFalsely
	}
	e.Detail = fmt.Sprintf("the gateway says: %s. The chain: %s", s.Reason, shown)
	a.note(e)
	return nil
}

// sameReason compares the words of a gateway with those of a transaction that
// had the request alone. The gateway cuts its own short, and those of a trial
// have more behind them.
func sameReason(said, shown string) bool {
	said, shown = admission.Bare(said), admission.Bare(shown)
	return shown != "" && (strings.HasPrefix(said, shown) || len(said) > 100 && strings.HasPrefix(shown, said))
}

func (a auditor) bearsOut(ctx context.Context, head clock, c *audited, from, until int64) (shown string, err error) {
	s := c.aside
	if command(c.signed) {
		switch {
		case c.put > 0 && c.put <= s.Height:
			c.borne = true
			return fmt.Sprintf("the topic has it since height %d", c.put), nil
		case s.ByHeight == 0:
		case s.Height-from >= maxHold:
			c.borne = true
			return fmt.Sprintf("it had its %d blocks", maxHold), nil
		default:
			agrees, open, err := a.node.batch(ctx, c.signed.Request.Settle.Terms, s.Height)
			if err != nil {
				return "", unsure(fmt.Sprintf("a node with the state of height %d", s.Height), "the node does not have the market at height %d: %v", s.Height, err)
			}
			if c.borne = !agrees || !open; c.borne {
				return fmt.Sprintf("the book did not take it at height %d", s.Height), nil
			}
			return fmt.Sprintf("the book gave its result at height %d and could take it", s.Height), nil
		}
	}
	for h := from + 1; h <= min(until, head.height); h++ {
		b, err := a.block(ctx, h)
		if err != nil {
			return "", err
		}
		came, err := a.came(ctx, b, c)
		if err != nil {
			return "", err
		}
		if came && c.refused == h {
			c.borne = sameReason(s.Reason, c.refusal)
			return fmt.Sprintf("it refused it at height %d: %s", h, c.refusal), nil
		}
		if came {
			return fmt.Sprintf("it took it at height %d and never refused it before", h), nil
		}
	}
	if c.refused > 0 {
		return fmt.Sprintf("no refusal by height %d. The first one is at %d: %s", until, c.refused, c.refusal), nil
	}
	return fmt.Sprintf("no refusal by height %d", until), nil
}
