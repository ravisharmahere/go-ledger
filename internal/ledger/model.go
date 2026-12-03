// Package ledger implements a double-entry ledger on PostgreSQL.
//
// Money moves only through transfers. A transfer debits one account and
// credits another with two entries that sum to zero, and it runs in a single
// database transaction with the balance updates.
package ledger

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Account holds money in a single currency. Amounts are in minor units.
type Account struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Currency      string    `json:"currency"`
	Balance       int64     `json:"balance"`
	AllowNegative bool      `json:"allow_negative"`
	CreatedAt     time.Time `json:"created_at"`
}

// Transfer is an atomic movement of money between two accounts.
type Transfer struct {
	ID             string    `json:"id"`
	IdempotencyKey string    `json:"idempotency_key"`
	FromAccountID  string    `json:"from_account_id"`
	ToAccountID    string    `json:"to_account_id"`
	Amount         int64     `json:"amount"`
	Currency       string    `json:"currency"`
	Status         string    `json:"status"`
	ReversalOf     *string   `json:"reversal_of,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// Entry is one leg of a transfer. Negative amounts are debits, positive are credits.
type Entry struct {
	ID         int64     `json:"id"`
	TransferID string    `json:"transfer_id"`
	AccountID  string    `json:"account_id"`
	Amount     int64     `json:"amount"`
	CreatedAt  time.Time `json:"created_at"`
}

// Transfer statuses.
const (
	StatusPosted   = "posted"
	StatusReversed = "reversed"
)

// Domain errors. The API layer maps these to HTTP status codes.
var (
	ErrNotFound            = errors.New("not found")
	ErrInvalidRequest      = errors.New("invalid request")
	ErrInsufficientFunds   = errors.New("insufficient funds")
	ErrCurrencyMismatch    = errors.New("currency mismatch")
	ErrIdempotencyConflict = errors.New("idempotency key reused with a different request")
	ErrAlreadyReversed     = errors.New("transfer already reversed")
)

var (
	uuidRe     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
)

// IsUUID reports whether s looks like a UUID.
func IsUUID(s string) bool { return uuidRe.MatchString(s) }

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, args...))
}

// CreateAccountParams are the inputs to CreateAccount.
type CreateAccountParams struct {
	Name          string `json:"name"`
	Currency      string `json:"currency"`
	AllowNegative bool   `json:"allow_negative"`
}

func (p CreateAccountParams) validate() error {
	if p.Name == "" || len(p.Name) > 200 {
		return invalid("name must be 1-200 characters")
	}
	if !currencyRe.MatchString(p.Currency) {
		return invalid("currency must be a 3-letter ISO code, e.g. INR")
	}
	return nil
}

// TransferParams are the inputs to Transfer.
type TransferParams struct {
	IdempotencyKey string `json:"-"`
	FromAccountID  string `json:"from_account_id"`
	ToAccountID    string `json:"to_account_id"`
	Amount         int64  `json:"amount"`
	Currency       string `json:"currency"`
}

func (p TransferParams) validate() error {
	if err := validateKey(p.IdempotencyKey); err != nil {
		return err
	}
	if !IsUUID(p.FromAccountID) || !IsUUID(p.ToAccountID) {
		return invalid("from_account_id and to_account_id must be UUIDs")
	}
	if p.FromAccountID == p.ToAccountID {
		return invalid("from and to accounts must differ")
	}
	if p.Amount <= 0 {
		return invalid("amount must be a positive integer in minor units")
	}
	if !currencyRe.MatchString(p.Currency) {
		return invalid("currency must be a 3-letter ISO code, e.g. INR")
	}
	return nil
}

func validateKey(key string) error {
	if key == "" || len(key) > 255 {
		return invalid("idempotency key must be 1-255 characters")
	}
	return nil
}

// ReconciliationReport is the result of re-deriving balances from entries.
type ReconciliationReport struct {
	OK                  bool                 `json:"ok"`
	CheckedAt           time.Time            `json:"checked_at"`
	AccountsChecked     int                  `json:"accounts_checked"`
	TransfersChecked    int                  `json:"transfers_checked"`
	BalanceMismatches   []BalanceMismatch    `json:"balance_mismatches"`
	UnbalancedTransfers []UnbalancedTransfer `json:"unbalanced_transfers"`
	CurrencyTotals      map[string]int64     `json:"currency_totals"`
}

// BalanceMismatch is an account whose stored balance differs from the sum of its entries.
type BalanceMismatch struct {
	AccountID     string `json:"account_id"`
	StoredBalance int64  `json:"stored_balance"`
	EntriesSum    int64  `json:"entries_sum"`
}

// UnbalancedTransfer is a transfer whose entries don't net to zero or aren't exactly two.
type UnbalancedTransfer struct {
	TransferID string `json:"transfer_id"`
	EntryCount int    `json:"entry_count"`
	Sum        int64  `json:"sum"`
}
