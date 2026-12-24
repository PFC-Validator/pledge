package types

// Profiles says who sees what. The code decides it, so it is not state that a
// message could change while the behaviour stays the same.
func Profiles() []Profile {
	const (
		everyone  = "everyone who reads blocks or the mempool"
		principal = "the order's principal, and whoever it shows the order to"
		solvers   = "the invited solvers"
	)
	return []Profile{
		{
			Name: "commit-reveal-batch", Version: 1,
			Disclosures: []Disclosure{
				{Field: "that an order was sealed, the committing account, the market, the round, the time and the gas", Audience: everyone, From: "the broadcast of MsgCommit"},
				{Field: "the vault's balance and any reservation, with its denom, amount and expiry", Audience: everyone, From: "the broadcast of the transaction that makes it"},
				{Field: "side, price, lots, principal, beneficiary, vault and fee terms", Audience: principal, From: "always"},
				{Field: "side, price, lots, principal, beneficiary, vault and fee terms", Audience: everyone, From: "the broadcast of MsgReveal, at the earliest in the reveal phase"},
				{Field: "that a sealed order was never revealed, and who sealed it", Audience: everyone, From: "the end of the reveal phase"},
				{Field: "the clearing price, every fill, its parties, amounts and fee", Audience: everyone, From: "the settlement"},
			},
			Unprotected: []string{
				"A trader can see the reveals of others and then not reveal, cancel, or take the funds away. Nothing is charged for it.",
				"Validators can leave a commitment or a reveal out of blocks until its phase is over. They cannot read a sealed order or change one.",
				"An order can fail after a round's price was found with it, for example when its vault's policy refuses the payment. The others then trade at that price or not at all.",
				"Whoever has an order and its salt can reveal it in the reveal phase.",
				"A reservation that is made before the reveal shows the denom and at least the size of the order.",
				"The number of sealed orders is public, and it proves nothing about how many traders there are.",
				"The market's owner can pause the market, and governance can change the fee. A round that this stops ends without a trade.",
				"Revealed orders and trades stay public for good.",
			},
		},
		{
			Name: "private-rfq", Version: 1,
			Disclosures: []Disclosure{
				{Field: "the taker's account, denoms, amount and time limit of a request", Audience: solvers, From: "the request"},
				{Field: "a solver's quote", Audience: "the taker, and whoever it shows the quote to", From: "the answer"},
				{Field: "the recipient, size, time limit and time of each message, and the network address of its sender", Audience: "the relay's operator", From: "the message"},
				{Field: "the recipient's account and that it asks for messages", Audience: "the relay's operator", From: "the first poll"},
				{Field: "the quote and the acceptance that are settled, their parties, amounts, app fees and community fee", Audience: everyone, From: "the broadcast of the transactions that submit them"},
			},
			Unprotected: []string{
				"Every invited solver learns the whole request, also the ones that do not win, and can trade on it or tell others.",
				"A solver can decline, stay silent, quote late or quote badly. Nothing punishes it.",
				"A solver can take the funds of a quote away before it is settled. The trade then fails and moves nothing.",
				"The relay can drop, delay or count messages. It cannot read or forge one.",
				"An encryption key that is stolen later opens the messages that were sent to it before.",
				"Settlement is as public as any other trade.",
			},
		},
	}
}
