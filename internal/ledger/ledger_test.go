package ledger

import (
	"errors"
	"testing"

	"github.com/lib/pq"
)

func TestValidate_BalancedEntries_Passes(t *testing.T) {
	entries := []Entry{
		{AccountID: 1, Type: Debit, AmountCents: 5000},
		{AccountID: 2, Type: Credit, AmountCents: 5000},
	}
	if err := Validate(entries); err != nil {
		t.Fatalf("expected balanced entries to pass, got error: %v", err)
	}
}

func TestValidate_UnbalancedEntries_Fails(t *testing.T) {
	entries := []Entry{
		{AccountID: 1, Type: Debit, AmountCents: 5000},
		{AccountID: 2, Type: Credit, AmountCents: 4000},
	}
	err := Validate(entries)
	if !errors.Is(err, ErrUnbalanced) {
		t.Fatalf("expected ErrUnbalanced, got: %v", err)
	}
}

func TestValidate_MultiLegTransaction_Passes(t *testing.T) {
	// One debit split across two credits — still valid as long as
	// the totals match. Real transactions aren't always 1-to-1.
	entries := []Entry{
		{AccountID: 1, Type: Debit, AmountCents: 10000},
		{AccountID: 2, Type: Credit, AmountCents: 6000},
		{AccountID: 3, Type: Credit, AmountCents: 4000},
	}
	if err := Validate(entries); err != nil {
		t.Fatalf("expected multi-leg balanced entries to pass, got error: %v", err)
	}
}

func TestValidate_TooFewEntries_Fails(t *testing.T) {
	entries := []Entry{
		{AccountID: 1, Type: Debit, AmountCents: 5000},
	}
	err := Validate(entries)
	if !errors.Is(err, ErrTooFewEntries) {
		t.Fatalf("expected ErrTooFewEntries, got: %v", err)
	}
}

func TestValidate_ZeroAmount_Fails(t *testing.T) {
	entries := []Entry{
		{AccountID: 1, Type: Debit, AmountCents: 0},
		{AccountID: 2, Type: Credit, AmountCents: 0},
	}
	err := Validate(entries)
	if !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount, got: %v", err)
	}
}

func TestValidate_NegativeAmount_Fails(t *testing.T) {
	entries := []Entry{
		{AccountID: 1, Type: Debit, AmountCents: -100},
		{AccountID: 2, Type: Credit, AmountCents: 100},
	}
	err := Validate(entries)
	if !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount, got: %v", err)
	}
}

func TestIsUniqueViolation_DetectsPostgresCode23505(t *testing.T) {
	pqErr := &pq.Error{Code: "23505"}
	if !isUniqueViolation(pqErr) {
		t.Fatal("expected isUniqueViolation to return true for SQLSTATE 23505")
	}
}

func TestIsUniqueViolation_IgnoresOtherErrors(t *testing.T) {
	if isUniqueViolation(errors.New("some other db error")) {
		t.Fatal("expected isUniqueViolation to return false for a non-pq error")
	}
	otherPqErr := &pq.Error{Code: "23503"} // foreign_key_violation
	if isUniqueViolation(otherPqErr) {
		t.Fatal("expected isUniqueViolation to return false for a different SQLSTATE code")
	}
}
func TestValidate_UnknownEntryType_Fails(t *testing.T) {
	entries := []Entry{
		{AccountID: 1, Type: "not-a-real-type", AmountCents: 100},
		{AccountID: 2, Type: Credit, AmountCents: 100},
	}
	if err := Validate(entries); err == nil {
		t.Fatal("expected an error for unknown entry type, got nil")
	}
}
