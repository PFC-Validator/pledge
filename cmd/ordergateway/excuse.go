package main

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// excuse is a reason for a delay that the audit accepts, or what it cannot
// explain. None of them proves anything, and a gateway can make some of them
// itself. So all are listed, with whoever is behind them, and many of a kind
// tell what one does not.
type excuse struct {
	Request string `json:"request"`
	Kind    string `json:"kind"`
	// Blocks is how many were excused, between the heights From and To.
	Blocks int64  `json:"blocks"`
	From   int64  `json:"from"`
	To     int64  `json:"to"`
	Detail string `json:"detail,omitempty"`
	// Full has the blocks that were too full, or those that had room and were
	// not used.
	Full []full `json:"full,omitempty"`
	// Settlement is the one that kept the queue, as the receipt names it, and
	// Ended what became of it.
	Settlement string `json:"settlement,omitempty"`
	Matcher    string `json:"matcher,omitempty"`
	Ended      string `json:"ended,omitempty"`
}

const (
	excusedFull       = "full block"
	excusedSettlement = "settlement ahead"
	excusedAccount    = "account not ready"
	excusedAside      = "stepped aside"
	// excusedFalsely is a reason to step aside that the chain does not show.
	excusedFalsely = "false excuse"
	// excusedUnexplained is a request that a whole promise of blocks with room
	// went by without. The gateway kept it, or the proposers left it out. Nothing
	// below proof is stronger.
	excusedUnexplained = "unexplained"
	// excusedUnknown is what nothing explains and nothing proves.
	excusedUnknown = "unknown"
	// excusedOpen is a request whose time is not over.
	excusedOpen = "open"
)

// full is how full a block was, and who proposed it. A limit of zero is none, or
// was not looked up because the block is empty.
type full struct {
	Height   int64   `json:"height"`
	Proposer string  `json:"proposer"`
	Gas      int64   `json:"gas"`
	MaxGas   int64   `json:"max_gas"`
	Bytes    int64   `json:"bytes"`
	MaxBytes int64   `json:"max_bytes"`
	By       []share `json:"by"`
}

// share is what one sender took of the room.
type share struct {
	Sender string `json:"sender"`
	Txs    int    `json:"txs"`
	Gas    int64  `json:"gas"`
	Bytes  int64  `json:"bytes"`
}

// use measures a block. A proposer counts the gas that is asked for and not
// what is used.
func use(b *block, limits room) full {
	f := full{Height: b.height, Proposer: b.proposer, MaxGas: limits.gas, MaxBytes: limits.bytes}
	by := map[string]*share{}
	for _, tx := range b.txs {
		c := contents(tx)
		who := cmp.Or(c.sender, "unknown")
		if by[who] == nil {
			by[who] = &share{Sender: who}
		}
		gas, bytes := int64(min(c.gas, 1<<40)), int64(len(tx))
		by[who].Txs++
		by[who].Gas += gas
		by[who].Bytes += bytes
		f.Gas += gas
		f.Bytes += bytes
	}
	for _, s := range by {
		f.By = append(f.By, *s)
	}
	slices.SortFunc(f.By, func(a, b share) int {
		return cmp.Or(cmp.Compare(b.Gas, a.Gas), cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Sender, b.Sender))
	})
	return f
}

// crowded means that a transaction may have had to wait. A gateway keeps its
// own to half a block, and a cancel needs what its principal asked for.
func (f full) crowded(q entry.Signed) bool {
	var bytes, gas int64
	if q.Kind == entry.KindCancel {
		bytes, gas = int64(len(q.Request.Cancel.Tx)), int64(min(contents(q.Request.Cancel.Tx).gas, 1<<40))
	}
	taken := func(used, need, most int64) bool { return most > 0 && used > 0 && (2*used > most || used+need > most) }
	return taken(f.Bytes, bytes, f.MaxBytes) || taken(f.Gas, gas, f.MaxGas)
}

// ledger collects the excuses for one delay.
type ledger struct {
	request string
	all     []excuse
}

func (l *ledger) of(kind string, height int64, detail string) *excuse {
	i := slices.IndexFunc(l.all, func(e excuse) bool { return e.Kind == kind && e.Detail == detail })
	if i < 0 {
		i = len(l.all)
		l.all = append(l.all, excuse{Request: l.request, Kind: kind, From: height, Detail: detail})
	}
	e := &l.all[i]
	e.To = height
	e.Blocks++
	return e
}

func (e excuse) String() string {
	out := fmt.Sprintf("%s for %d blocks from height %d to %d", e.Kind, e.Blocks, e.From, e.To)
	if e.Detail != "" {
		out += " (" + e.Detail + ")"
	}
	if e.Kind == excusedFull {
		if by := fillers(e.Full); len(by) > 0 {
			out += fmt.Sprintf(", most of it by %s in %d of them", by[0].Sender, by[0].Blocks)
		}
	}
	return out
}

// held lists the settlements that a receipt names, when the request came so
// late that it used the blocks that they add to the promise.
func (a auditor) held(ctx context.Context, c *audited, until int64) error {
	p := c.promise
	used := until - (p.ByHeight - p.HoldBlocks)
	if p.HoldBlocks <= 0 || used <= 0 {
		return nil
	}
	if len(p.Settlements) == 0 {
		a.note(excuse{Request: c.signed.Key(), Kind: excusedSettlement, Blocks: used, From: until - used, To: until, Detail: "the receipt names none"})
		return nil
	}
	for _, s := range p.Settlements {
		id := fmt.Sprintf("%x", s.Digest)
		k, _, err := a.node.command(ctx, a.topic, id)
		if err != nil {
			return err
		}
		e := excuse{Request: c.signed.Key(), Kind: excusedSettlement, Settlement: id, Matcher: s.Matcher, Ended: "never on the topic", From: p.Height, To: until}
		if k != nil {
			from, err := a.node.entered(ctx, a.topic, k.Sequence)
			if err != nil {
				return err
			}
			if k.ResolvedHeight > 0 {
				e.To = min(until, k.ResolvedHeight)
			}
			e.From = max(p.Height, from)
			switch k.State {
			case topics.CommandState_COMMAND_STATE_SUCCEEDED:
				e.Ended = "settled"
			case topics.CommandState_COMMAND_STATE_PENDING:
				e.Ended = "still open"
			default:
				e.Ended = "not settled: " + k.Reason
			}
			e.Blocks = max(0, min(e.To-e.From, maxHold))
		}
		if k == nil || e.Blocks > 0 {
			a.note(e)
		}
	}
	return nil
}

// totals are what the excuses of all requests come to. A block or a settlement
// that excuses many requests counts once.
type totals struct {
	Gateway  string `json:"gateway"`
	Requests int    `json:"requests"`
	Findings int    `json:"findings"`
	Proved   int    `json:"proved"`
	// Excused is how many requests came later than promised with an excuse, or
	// used the blocks that settlements add.
	Excused int `json:"excused"`
	// FalseExcuses and Unknown count the excuses of these kinds.
	FalseExcuses int `json:"false_excuses"`
	Unknown      int `json:"unknown"`
	// Unexplained counts requests, QuietBlocks the blocks that went by without
	// them, and Proposers whose blocks these were. A gateway that keeps requests
	// is passed over by all proposers alike.
	Unexplained int        `json:"unexplained"`
	QuietBlocks int        `json:"quiet_blocks"`
	Proposers   []proposer `json:"proposers"`
	FullBlocks  int        `json:"full_blocks"`
	Fillers     []filler   `json:"fillers"`
	Matchers    []keeper   `json:"matchers"`
}

// filler is somebody whose transactions were in blocks that were too full.
type filler struct {
	Sender string `json:"sender"`
	Blocks int    `json:"blocks"`
	Txs    int    `json:"txs"`
	Gas    int64  `json:"gas"`
	Bytes  int64  `json:"bytes"`
}

// proposer is a validator whose blocks had room for a request and left it out.
type proposer struct {
	Proposer string `json:"proposer"`
	Blocks   int    `json:"blocks"`
}

// keeper is a matcher whose settlements kept others waiting.
type keeper struct {
	Matcher     string `json:"matcher"`
	Settlements int    `json:"settlements"`
	Settled     int    `json:"settled"`
	Blocks      int64  `json:"blocks"`
}

func fillers(blocks []full) (out []filler) {
	out = []filler{}
	at := map[string]int{}
	for _, b := range blocks {
		for _, s := range b.By {
			i, ok := at[s.Sender]
			if !ok {
				i = len(out)
				at[s.Sender], out = i, append(out, filler{Sender: s.Sender})
			}
			out[i].Blocks++
			out[i].Txs += s.Txs
			out[i].Gas += s.Gas
			out[i].Bytes += s.Bytes
		}
	}
	slices.SortStableFunc(out, func(a, b filler) int { return cmp.Or(cmp.Compare(b.Gas, a.Gas), cmp.Compare(b.Bytes, a.Bytes)) })
	return out
}

func sum(gateway string, requests int, found []finding, excuses []excuse) totals {
	t := totals{Gateway: gateway, Requests: requests, Findings: len(found), Matchers: []keeper{}, Proposers: []proposer{}}
	for _, f := range found {
		if f.Proof {
			t.Proved++
		}
	}
	excused, seen, quiet := map[string]bool{}, map[int64]bool{}, map[int64]string{}
	var blocks []full
	// The longest wait for a settlement is how long it kept the queue.
	longest := map[string]excuse{}
	for _, e := range excuses {
		switch e.Kind {
		case excusedFalsely:
			t.FalseExcuses++
		case excusedUnknown:
			t.Unknown++
		case excusedOpen:
		case excusedUnexplained:
			t.Unexplained++
			for _, f := range e.Full {
				quiet[f.Height] = f.Proposer
			}
			continue
		default:
			excused[e.Request] = true
		}
		for _, f := range e.Full {
			if !seen[f.Height] {
				seen[f.Height], blocks = true, append(blocks, f)
			}
		}
		if was, ok := longest[e.Settlement]; e.Settlement != "" && (!ok || e.Blocks > was.Blocks) {
			longest[e.Settlement] = e
		}
	}
	proposed := map[string]int{}
	for _, who := range quiet {
		proposed[who]++
	}
	for who, n := range proposed {
		t.Proposers = append(t.Proposers, proposer{who, n})
	}
	slices.SortFunc(t.Proposers, func(a, b proposer) int {
		return cmp.Or(cmp.Compare(b.Blocks, a.Blocks), cmp.Compare(a.Proposer, b.Proposer))
	})
	t.QuietBlocks = len(quiet)
	by := map[string]*keeper{}
	for _, e := range longest {
		k := by[e.Matcher]
		if k == nil {
			k = &keeper{Matcher: e.Matcher}
			by[e.Matcher] = k
		}
		k.Settlements++
		k.Blocks += e.Blocks
		if e.Ended == "settled" {
			k.Settled++
		}
	}
	for _, k := range by {
		t.Matchers = append(t.Matchers, *k)
	}
	slices.SortFunc(t.Matchers, func(a, b keeper) int {
		return cmp.Or(cmp.Compare(b.Blocks, a.Blocks), cmp.Compare(a.Matcher, b.Matcher))
	})
	t.Excused, t.FullBlocks, t.Fillers = len(excused), len(blocks), fillers(blocks)
	return t
}
