package types

import (
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Validate checks a calendar.
func (c Calendar) Validate() error {
	if err := (Ref{Id: c.Id, Version: c.Version}).Validate(); err != nil {
		return err
	}
	if _, err := pledgeway.Address("authority", c.Authority); err != nil {
		return err
	}
	if len(c.Sessions) == 0 || len(c.Sessions) > MaxSessions || len(c.Closures) > MaxClosures || c.Height < 0 {
		return invalid("calendar %s has 1 to %d sessions and at most %d closures", c.Id, MaxSessions, MaxClosures)
	}
	last := uint32(0)
	for _, s := range c.Sessions {
		if s.Opens < last || s.Closes <= s.Opens || s.Closes > week {
			return invalid("the sessions of %s overlap or leave the week", c.Id)
		}
		last = s.Closes
	}
	until := int64(0)
	for _, x := range c.Closures {
		if x.From < until || x.Until <= x.From {
			return invalid("the closures of %s overlap or are empty", c.Id)
		}
		until = x.Until
	}
	return nil
}

// OpenAt reports whether a session is open at a time in Unix seconds.
func (c Calendar) OpenAt(unix int64) bool {
	for _, x := range c.Closures {
		if x.From <= unix && unix < x.Until {
			return false
		}
	}
	// Unix time began on a Thursday.
	second := (unix + 3*24*60*60) % week
	for _, s := range c.Sessions {
		if int64(s.Opens) <= second && second < int64(s.Closes) {
			return true
		}
	}
	return false
}

// Validate checks a halt's record.
func (h Halt) Validate() error {
	if err := (Ref{Id: h.Calendar, Version: h.Revision}).Validate(); err != nil {
		return err
	}
	if _, err := pledgeway.Address("signer", h.Signer); err != nil {
		return err
	}
	if h.Height < 0 || h.Reason == "" {
		return invalid("a halt of %s needs a reason", h.Calendar)
	}
	return text("reason", h.Reason)
}

// Validate checks a pin.
func (p Pin) Validate() error {
	if sdk.ValidateDenom(p.BaseDenom) != nil || sdk.ValidateDenom(p.QuoteDenom) != nil || p.BaseDenom == p.QuoteDenom {
		return invalid("a pin needs two different denoms")
	}
	return p.Source.Validate()
}
