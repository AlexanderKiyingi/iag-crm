package store

import "errors"

var (
	ErrInvalidInput = errors.New("invalid input")
	ErrConflict     = errors.New("conflict")
	// ErrNotFound marks a named record that does not exist or is outside the
	// caller's scope (the two are deliberately indistinguishable).
	ErrNotFound = errors.New("not found")
)
