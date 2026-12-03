package ledger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Postgres error codes we react to.
const (
	pgSerializationFailure = "40001"
	pgDeadlockDetected     = "40P01"
	pgUniqueViolation      = "23505"
	pgForeignKeyViolation  = "23503"
	pgCheckViolation       = "23514"
)

const maxTxAttempts = 5

// Service is the ledger's application layer.
type Service struct {
	db *sql.DB
}

// New returns a Service backed by db.
func New(db *sql.DB) *Service { return &Service{db: db} }

// CreateAccount opens a new account with a zero balance.
func (s *Service) CreateAccount(ctx context.Context, p CreateAccountParams) (Account, error) {
	if err := p.validate(); err != nil {
		return Account{}, err
	}
	var a Account
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO accounts (name, currency, allow_negative)
		VALUES ($1, $2, $3)
		RETURNING id, name, currency, balance, allow_negative, created_at`,
		p.Name, p.Currency, p.AllowNegative,
	).Scan(&a.ID, &a.Name, &a.Currency, &a.Balance, &a.AllowNegative, &a.CreatedAt)
	if err != nil {
		return Account{}, fmt.Errorf("create account: %w", err)
	}
	return a, nil
}

// GetAccount returns an account by ID.
func (s *Service) GetAccount(ctx context.Context, id string) (Account, error) {
	if !IsUUID(id) {
		return Account{}, ErrNotFound
	}
	var a Account
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, currency, balance, allow_negative, created_at
		FROM accounts WHERE id = $1`, id,
	).Scan(&a.ID, &a.Name, &a.Currency, &a.Balance, &a.AllowNegative, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	if err != nil {
		return Account{}, fmt.Errorf("get account: %w", err)
	}
	return a, nil
}

// ListEntries returns an account's entries in insertion order using keyset
// pagination: pass the last seen entry ID as afterID to get the next page.
func (s *Service) ListEntries(ctx context.Context, accountID string, afterID int64, limit int) ([]Entry, error) {
	if _, err := s.GetAccount(ctx, accountID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, transfer_id, account_id, amount, created_at
		FROM entries
		WHERE account_id = $1 AND id > $2
		ORDER BY id
		LIMIT $3`, accountID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list entries: %w", err)
	}
	defer rows.Close()

	entries := make([]Entry, 0, limit)
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.TransferID, &e.AccountID, &e.Amount, &e.CreatedAt); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// GetTransfer returns a transfer by ID.
func (s *Service) GetTransfer(ctx context.Context, id string) (Transfer, error) {
	if !IsUUID(id) {
		return Transfer{}, ErrNotFound
	}
	return getTransfer(ctx, s.db, `id = $1`, id)
}

// Transfer moves money between two accounts.
//
// It is idempotent on p.IdempotencyKey: repeating a request with the same key
// and body returns the original transfer with replayed=true, and reusing a key
// with a different body fails with ErrIdempotencyConflict. A request that
// fails (for example with ErrInsufficientFunds) is rolled back completely, so
// the same key can be retried later.
func (s *Service) Transfer(ctx context.Context, p TransferParams) (t Transfer, replayed bool, err error) {
	if err := p.validate(); err != nil {
		return Transfer{}, false, err
	}
	args := postArgs{
		key:      p.IdempotencyKey,
		hash:     hashRequest("transfer", p.FromAccountID, p.ToAccountID, strconv.FormatInt(p.Amount, 10), p.Currency),
		from:     p.FromAccountID,
		to:       p.ToAccountID,
		amount:   p.Amount,
		currency: p.Currency,
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		t, replayed, err = post(ctx, tx, args)
		return err
	})
	return t, replayed, err
}

// Reverse posts a transfer in the opposite direction (a refund) and marks the
// original as reversed. A transfer can be reversed at most once, and the
// operation is idempotent on idempotencyKey.
func (s *Service) Reverse(ctx context.Context, transferID, idempotencyKey string) (t Transfer, replayed bool, err error) {
	if err := validateKey(idempotencyKey); err != nil {
		return Transfer{}, false, err
	}
	if !IsUUID(transferID) {
		return Transfer{}, false, ErrNotFound
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		orig, err := getTransfer(ctx, tx, `id = $1`, transferID)
		if err != nil {
			return err
		}
		if orig.ReversalOf != nil {
			return invalid("a reversal cannot itself be reversed")
		}
		t, replayed, err = post(ctx, tx, postArgs{
			key:        idempotencyKey,
			hash:       hashRequest("reverse", transferID),
			from:       orig.ToAccountID,
			to:         orig.FromAccountID,
			amount:     orig.Amount,
			currency:   orig.Currency,
			reversalOf: &orig.ID,
		})
		return err
	})
	return t, replayed, err
}

type postArgs struct {
	key, hash          string
	from, to, currency string
	amount             int64
	reversalOf         *string
}

// post does the work of a transfer inside an open transaction.
//
// Locking strategy (READ COMMITTED):
//  1. Claim the idempotency key with INSERT ... ON CONFLICT DO NOTHING. A
//     concurrent request with the same key blocks on the unique index until we
//     commit or roll back, then either replays our result or proceeds.
//  2. Lock both account rows with SELECT ... ORDER BY id FOR NO KEY UPDATE.
//     Locking in a global order (by ID) means two opposite transfers A->B and
//     B->A can never wait on each other in a cycle, so they can't deadlock.
//     NO KEY UPDATE (rather than UPDATE) doesn't conflict with the KEY SHARE
//     locks taken by the foreign-key checks in step 1.
//  3. Check currency and funds against the locked, current balances.
//  4. Write the two entries and update both balances.
func post(ctx context.Context, tx *sql.Tx, a postArgs) (Transfer, bool, error) {
	var id string
	err := tx.QueryRowContext(ctx, `
		INSERT INTO transfers (idempotency_key, request_hash, from_account_id, to_account_id, amount, currency, reversal_of)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING id`,
		a.key, a.hash, a.from, a.to, a.amount, a.currency, a.reversalOf,
	).Scan(&id)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return replay(ctx, tx, a)
	case err != nil:
		return Transfer{}, false, mapInsertErr(err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id, currency, balance, allow_negative
		FROM accounts
		WHERE id = ANY($1)
		ORDER BY id
		FOR NO KEY UPDATE`, pq.Array([]string{a.from, a.to}))
	if err != nil {
		return Transfer{}, false, fmt.Errorf("lock accounts: %w", err)
	}
	type locked struct {
		currency      string
		balance       int64
		allowNegative bool
	}
	accts := make(map[string]locked, 2)
	for rows.Next() {
		var id string
		var l locked
		if err := rows.Scan(&id, &l.currency, &l.balance, &l.allowNegative); err != nil {
			rows.Close()
			return Transfer{}, false, err
		}
		accts[id] = l
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Transfer{}, false, err
	}

	from, okFrom := accts[a.from]
	to, okTo := accts[a.to]
	if !okFrom || !okTo {
		return Transfer{}, false, ErrNotFound
	}
	if from.currency != a.currency || to.currency != a.currency {
		return Transfer{}, false, ErrCurrencyMismatch
	}
	if !from.allowNegative && from.balance < a.amount {
		return Transfer{}, false, ErrInsufficientFunds
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO entries (transfer_id, account_id, amount)
		VALUES ($1, $2, $3), ($1, $4, $5)`,
		id, a.from, -a.amount, a.to, a.amount); err != nil {
		return Transfer{}, false, fmt.Errorf("insert entries: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE accounts
		SET balance = balance + CASE WHEN id = $1 THEN -$3::bigint ELSE $3::bigint END,
		    updated_at = now()
		WHERE id IN ($1, $2)`, a.from, a.to, a.amount); err != nil {
		return Transfer{}, false, mapInsertErr(err)
	}

	if a.reversalOf != nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE transfers SET status = $2 WHERE id = $1`, *a.reversalOf, StatusReversed); err != nil {
			return Transfer{}, false, fmt.Errorf("mark reversed: %w", err)
		}
	}

	t, err := getTransfer(ctx, tx, `id = $1`, id)
	return t, false, err
}

// replay handles a request whose idempotency key already exists.
func replay(ctx context.Context, tx *sql.Tx, a postArgs) (Transfer, bool, error) {
	var storedHash string
	if err := tx.QueryRowContext(ctx,
		`SELECT request_hash FROM transfers WHERE idempotency_key = $1`, a.key,
	).Scan(&storedHash); err != nil {
		return Transfer{}, false, fmt.Errorf("load idempotent transfer: %w", err)
	}
	if storedHash != a.hash {
		return Transfer{}, false, ErrIdempotencyConflict
	}
	t, err := getTransfer(ctx, tx, `idempotency_key = $1`, a.key)
	return t, true, err
}

func mapInsertErr(err error) error {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return err
	}
	switch string(pqErr.Code) {
	case pgForeignKeyViolation:
		return ErrNotFound
	case pgUniqueViolation:
		if pqErr.Constraint == "transfers_reversal_of_uq" {
			return ErrAlreadyReversed
		}
	case pgCheckViolation:
		// The balance_non_negative constraint is a last line of defence; the
		// explicit check in post() should always fire first.
		if pqErr.Constraint == "balance_non_negative" {
			return ErrInsufficientFunds
		}
	}
	return err
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getTransfer(ctx context.Context, q querier, where string, arg any) (Transfer, error) {
	var t Transfer
	var reversalOf sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT id, idempotency_key, from_account_id, to_account_id, amount, currency, status, reversal_of, created_at
		FROM transfers WHERE `+where, arg,
	).Scan(&t.ID, &t.IdempotencyKey, &t.FromAccountID, &t.ToAccountID, &t.Amount, &t.Currency, &t.Status, &reversalOf, &t.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Transfer{}, ErrNotFound
	}
	if err != nil {
		return Transfer{}, fmt.Errorf("get transfer: %w", err)
	}
	if reversalOf.Valid {
		t.ReversalOf = &reversalOf.String
	}
	return t, nil
}

// Reconcile re-derives every balance from the entries table and checks the
// double-entry invariants. It reads from a single REPEATABLE READ snapshot so
// the report is consistent even while transfers are being posted.
func (s *Service) Reconcile(ctx context.Context) (ReconciliationReport, error) {
	r := ReconciliationReport{
		CheckedAt:           time.Now().UTC(),
		BalanceMismatches:   []BalanceMismatch{},
		UnbalancedTransfers: []UnbalancedTransfer{},
		CurrencyTotals:      map[string]int64{},
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return r, err
	}
	defer tx.Rollback() //nolint:errcheck // read-only

	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM accounts`).Scan(&r.AccountsChecked); err != nil {
		return r, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM transfers`).Scan(&r.TransfersChecked); err != nil {
		return r, err
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT a.id, a.balance, COALESCE(e.total, 0)
		FROM accounts a
		LEFT JOIN (SELECT account_id, SUM(amount) AS total FROM entries GROUP BY account_id) e
		       ON e.account_id = a.id
		WHERE a.balance <> COALESCE(e.total, 0)
		ORDER BY a.id`)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var m BalanceMismatch
		if err := rows.Scan(&m.AccountID, &m.StoredBalance, &m.EntriesSum); err != nil {
			rows.Close()
			return r, err
		}
		r.BalanceMismatches = append(r.BalanceMismatches, m)
	}
	rows.Close()

	rows, err = tx.QueryContext(ctx, `
		SELECT t.id, count(e.id), COALESCE(SUM(e.amount), 0)
		FROM transfers t
		LEFT JOIN entries e ON e.transfer_id = t.id
		GROUP BY t.id
		HAVING count(e.id) <> 2 OR COALESCE(SUM(e.amount), 0) <> 0
		ORDER BY t.id`)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var u UnbalancedTransfer
		if err := rows.Scan(&u.TransferID, &u.EntryCount, &u.Sum); err != nil {
			rows.Close()
			return r, err
		}
		r.UnbalancedTransfers = append(r.UnbalancedTransfers, u)
	}
	rows.Close()

	// Money is only ever moved, never created, so each currency nets to zero
	// across all accounts (funding accounts with allow_negative hold the
	// matching negative balance).
	rows, err = tx.QueryContext(ctx, `SELECT currency, SUM(balance) FROM accounts GROUP BY currency`)
	if err != nil {
		return r, err
	}
	currencyOK := true
	for rows.Next() {
		var cur string
		var total int64
		if err := rows.Scan(&cur, &total); err != nil {
			rows.Close()
			return r, err
		}
		r.CurrencyTotals[cur] = total
		if total != 0 {
			currencyOK = false
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}

	r.OK = len(r.BalanceMismatches) == 0 && len(r.UnbalancedTransfers) == 0 && currencyOK
	return r, nil
}

// withTx runs fn in a transaction and retries on serialization failures and
// deadlocks, which Postgres expects clients to retry.
func (s *Service) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	var err error
	for attempt := 1; attempt <= maxTxAttempts; attempt++ {
		err = s.runTx(ctx, fn)
		if err == nil || !isRetryable(err) {
			return err
		}
		backoff := time.Duration(attempt*attempt)*5*time.Millisecond + time.Duration(rand.IntN(5))*time.Millisecond
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return fmt.Errorf("transaction failed after %d attempts: %w", maxTxAttempts, err)
}

func (s *Service) runTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func isRetryable(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		code := string(pqErr.Code)
		return code == pgSerializationFailure || code == pgDeadlockDetected
	}
	return false
}

func hashRequest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])
}
