package store

import "errors"

var (
	ErrInvalidInput = errors.New("invalid input")
	ErrConflict     = errors.New("conflict")
	// ErrNotFound marks a named record that does not exist or is outside the
	// caller's scope (the two are deliberately indistinguishable).
	ErrNotFound = errors.New("not found")
)

// ErrDealARBooked: a won deal with a booked finance receivable cannot be
// moved out of won until the receivable is reversed in finance.
var ErrDealARBooked = errors.New("deal has a booked finance receivable")
