package store

import (
	"errors"
	"fmt"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

var (
	// ErrInvalidInput indicates a missing, malformed, or out-of-range store argument.
	ErrInvalidInput = errors.New("store invalid input")
	// ErrNotFound indicates the requested entity does not exist.
	ErrNotFound = errors.New("store record not found")
	// ErrConflict indicates a uniqueness violation, optimistic version mismatch, or immutability violation.
	ErrConflict = errors.New("store conflict")
	// ErrStaleEpoch indicates a run or step mutation failed monotonic lease epoch fencing.
	ErrStaleEpoch = fmt.Errorf("%w: stale run epoch", ErrConflict)
	// ErrInvalidTransition indicates a disallowed run or action state transition.
	ErrInvalidTransition = errors.New("store invalid state transition")
	// ErrMigrationConflict indicates an incompatible, altered, or non-monotonic extension migration.
	ErrMigrationConflict = fmt.Errorf("%w: migration conflict", ErrConflict)
	// ErrClosed indicates an operation was attempted after Store.Close.
	ErrClosed = errors.New("store closed")
)

func mapSQLiteErr(err error) error {
	if err == nil {
		return nil
	}
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return err
	}
	switch se.Code() {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE,
		sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY,
		sqlite3.SQLITE_CONSTRAINT_TRIGGER:
		return fmt.Errorf("%w: %w", ErrConflict, err)
	case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY,
		sqlite3.SQLITE_CONSTRAINT_CHECK,
		sqlite3.SQLITE_CONSTRAINT_NOTNULL,
		sqlite3.SQLITE_CONSTRAINT_DATATYPE:
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	default:
		return err
	}
}
