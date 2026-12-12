package store

import "errors"

var (
	ErrInvalidInput = errors.New("invalid input")
	ErrConflict     = errors.New("conflict")
)

// ErrDealARBooked: a won deal with a booked finance receivable cannot be
// moved out of won until the receivable is reversed in finance.
var ErrDealARBooked = errors.New("deal has a booked finance receivable")
