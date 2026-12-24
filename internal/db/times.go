package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var errTimeType = errors.New("time column is not an integer")

// Millis returns t the way the relational schema stores times: Unix milliseconds.
func Millis(t time.Time) int64 { return t.UnixMilli() }

// NullMillis is Millis for an optional time; nil is stored as NULL.
func NullMillis(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

// ScanTime returns a scanner that reads a stored time into t.
func ScanTime(t *time.Time) sql.Scanner { return &timeScanner{dest: t} }

// ScanNullTime returns a scanner that reads an optional stored time into t.
func ScanNullTime(t **time.Time) sql.Scanner { return &nullTimeScanner{dest: t} }

type timeScanner struct{ dest *time.Time }

// Scan implements sql.Scanner.
func (s *timeScanner) Scan(src any) error {
	ms, ok := src.(int64)
	if !ok {
		return fmt.Errorf("%w: %T", errTimeType, src)
	}
	*s.dest = time.UnixMilli(ms).UTC()
	return nil
}

type nullTimeScanner struct{ dest **time.Time }

// Scan implements sql.Scanner.
func (s *nullTimeScanner) Scan(src any) error {
	if src == nil {
		*s.dest = nil
		return nil
	}
	var t time.Time
	err := (&timeScanner{dest: &t}).Scan(src)
	if err != nil {
		return err
	}
	*s.dest = &t
	return nil
}
