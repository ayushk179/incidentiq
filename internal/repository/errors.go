package repository

import "errors"

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	// ErrNoWork means no incident is currently claimable. It is an expected
	// outcome for a polling worker, not a failure.
	ErrNoWork = errors.New("no claimable work")
)
