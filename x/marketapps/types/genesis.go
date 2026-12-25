package types

import (
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

type versionID struct {
	app    string
	number uint32
}

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	latest, missing := make(map[string]uint32, len(g.Apps)), make(map[string]uint32, len(g.Apps))
	for _, a := range g.Apps {
		if _, _, err := pledgeway.ParseRef(a.Id, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if _, ok := missing[a.Id]; ok {
			return invalid("app %s appears twice", a.Id)
		}
		if a.Latest == 0 || a.RegisteredHeight < 0 {
			return invalid("app %s is not in a possible state", a.Id)
		}
		latest[a.Id], missing[a.Id] = a.Latest, a.Latest
	}
	versions := make(map[versionID]bool, len(g.Versions))
	bound, owners := map[IntentRef]bool{}, map[string]string{}
	for _, v := range g.Versions {
		id := versionID{v.App, v.Number}
		if v.Number == 0 || v.Number > latest[v.App] || versions[id] {
			return invalid("version %d of %.260q belongs to no app or appears twice", v.Number, v.App)
		}
		versions[id] = true
		missing[v.App]--
		if err := v.Release.Validate(v.App, Ceilings()); err != nil {
			return err
		}
		if v.Listed != (v.ListingReference != "") || len(v.ListingReference) > int(Ceilings().MaxTextLength) || v.PublishedHeight < 0 {
			return invalid("version %d of %s is not in a possible state", v.Number, v.App)
		}
		for _, i := range v.Release.Intents {
			if bound[i] {
				return invalid("type %s version %d belongs to two versions", i.Type, i.Version)
			}
			if app, ok := owners[i.Type]; ok && app != v.App {
				return invalid("type %s belongs to two apps", i.Type)
			}
			bound[i], owners[i.Type] = true, v.App
		}
	}
	for _, a := range g.Apps {
		if missing[a.Id] != 0 {
			return invalid("app %s lacks versions", a.Id)
		}
	}
	open := make(map[string]bool, len(g.OpenIntents))
	for _, i := range g.OpenIntents {
		if err := marketexecution.ValidateOrderID(i.IntentId); err != nil {
			return err
		}
		if open[i.IntentId] || !versions[versionID{i.App, i.Version}] {
			return invalid("open intent %s belongs to no version or appears twice", i.IntentId)
		}
		open[i.IntentId] = true
	}
	return nil
}
