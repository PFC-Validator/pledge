package types

import "slices"

// Action is something a module does, and whether it can have a price.
type Action struct {
	Module, Name string
	Class        Class
	// Formulas are the ways to price a billable action.
	Formulas []Formula
}

func free(module string, names ...string) (out []Action) {
	for _, n := range names {
		out = append(out, Action{Module: module, Name: n, Class: Class_CLASS_ZERO})
	}
	return out
}

func billable(module, name string, formulas ...Formula) []Action {
	return []Action{{Module: module, Name: name, Class: Class_CLASS_BILLABLE, Formulas: formulas}}
}

const (
	fixed = Formula_FORMULA_FIXED
	share = Formula_FORMULA_SHARE
)

// catalogue follows the coverage table of the revenue design. Principal,
// checks, revocation, pauses, recovery and reads are free for good, so no
// schedule can take a fee out of money that is only passing through.
var catalogue = slices.Concat(
	billable("intents", "trade", share), billable("intents", "fill", fixed, share), free("intents", "enqueue", "cancel", "failed_fill"),
	billable("attestation", "issuer_registration", fixed), billable("attestation", "record", fixed), free("attestation", "verification", "revoke"),
	billable("topics", "publish", fixed), billable("topics", "delivery", fixed), free("topics", "receipt", "callback"),
	billable("policy", "configuration", fixed), free("policy", "check", "revoke", "pause"),
	billable("operationalrisk", "scope_registration", fixed), free("operationalrisk", "check", "trip", "reconcile", "recovery"),
	billable("collateral", "custody", fixed, share), billable("collateral", "reservation", fixed), free("collateral", "principal"),
	billable("obligations", "servicing", fixed, share), billable("obligations", "reconciliation", fixed), free("obligations", "principal", "journal"),
	billable("agents", "mandate", fixed), billable("agents", "paid_service", share), free("agents", "delegated_execution", "revoke"),
	billable("payments", "settlement", fixed, share), free("payments", "refund"),
	billable("dispatch", "call", fixed), free("dispatch", "redelivery", "reply"),
	billable("routes", "completion", fixed, share), free("routes", "timeout", "refund"),
	billable("randomness", "draw", fixed), free("randomness", "contribution", "proof_read"),
	billable("priceoracle", "feed_registration", fixed), free("priceoracle", "read", "observation"),
	billable("listoracle", "source_registration", fixed), free("listoracle", "read", "observation"),
	free("voteext", "transport"),
	billable("marketdata", "asset_registration", fixed), billable("marketdata", "data_service", fixed), free("marketdata", "read", "valuation"),
	billable("liquidstaking", "staking_service", share), free("liquidstaking", "principal", "transfer"),
	// The book and the manager have their own split of realized pool fees.
	free("alliancelp", "position_fees", "principal"), free("liquidity", "maintenance"), free("incentives", "reward"),
	billable("vaults", "service", share), free("vaults", "accounting"),
	billable("marketrisk", "service", share), free("marketrisk", "check"),
	billable("liquidationqueue", "service", share), free("liquidationqueue", "accounting"),
	free("poolguard", "check"),
	billable("marketexecution", "trade", share), free("marketexecution", "cancel", "read"),
	billable("perpetuals", "trade", share), free("perpetuals", "funding", "margin", "risk_check"),
	billable("jobs", "scheduling", fixed), free("jobs", "keeper_reward", "epoch_accounting"),
	free("ticker", "tick"),
	free("fees", "administration"),
	// Message families the chain had before. They keep their own charges,
	// such as gas or the price of a new token.
	free("alliance", "inherited"), free("auth", "inherited"), free("authz", "inherited"), free("bank", "inherited"), free("consensus", "inherited"),
	free("distribution", "inherited"), free("evidence", "inherited"), free("feegrant", "inherited"), free("feeshare", "inherited"),
	free("gov", "inherited"), free("ibc", "inherited"), free("interchainaccounts", "inherited"), free("ratelimit", "inherited"),
	free("slashing", "inherited"), free("staking", "inherited"), free("tokenfactory", "inherited"), free("transfer", "inherited"),
	free("upgrade", "inherited"), free("vesting", "inherited"), free("wasm", "inherited"),
)

// Catalogue lists every known action, module by module.
func Catalogue() []Action { return slices.Clone(catalogue) }

// FindAction returns a known action.
func FindAction(module, name string) (Action, bool) {
	i := slices.IndexFunc(catalogue, func(a Action) bool { return a.Module == module && a.Name == name })
	if i < 0 {
		return Action{}, false
	}
	return catalogue[i], true
}

// KnownModule reports whether the catalogue has the module.
func KnownModule(module string) bool {
	return slices.ContainsFunc(catalogue, func(a Action) bool { return a.Module == module })
}
