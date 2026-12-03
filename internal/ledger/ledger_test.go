package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravisharmahere/go-ledger/internal/ledger"
	"github.com/ravisharmahere/go-ledger/internal/testutil"
)

var ctx = context.Background()

func newService(t *testing.T) *ledger.Service {
	t.Helper()
	return ledger.New(testutil.DB(t))
}

func mustAccount(t *testing.T, s *ledger.Service, name string, allowNegative bool) ledger.Account {
	t.Helper()
	a, err := s.CreateAccount(ctx, ledger.CreateAccountParams{Name: name, Currency: "INR", AllowNegative: allowNegative})
	if err != nil {
		t.Fatalf("create account %s: %v", name, err)
	}
	return a
}

func mustTransfer(t *testing.T, s *ledger.Service, key string, from, to ledger.Account, amount int64) ledger.Transfer {
	t.Helper()
	tr, _, err := s.Transfer(ctx, ledger.TransferParams{
		IdempotencyKey: key, FromAccountID: from.ID, ToAccountID: to.ID, Amount: amount, Currency: "INR",
	})
	if err != nil {
		t.Fatalf("transfer %s: %v", key, err)
	}
	return tr
}

func balance(t *testing.T, s *ledger.Service, a ledger.Account) int64 {
	t.Helper()
	got, err := s.GetAccount(ctx, a.ID)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}
	return got.Balance
}

func assertReconciled(t *testing.T, s *ledger.Service) {
	t.Helper()
	rep, err := s.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !rep.OK {
		t.Fatalf("reconciliation failed: %+v", rep)
	}
}

func TestTransferMovesMoney(t *testing.T) {
	s := newService(t)
	bank := mustAccount(t, s, "bank-settlement", true)
	alice := mustAccount(t, s, "alice", false)
	bob := mustAccount(t, s, "bob", false)

	mustTransfer(t, s, "fund-alice", bank, alice, 10_000)
	mustTransfer(t, s, "alice-to-bob", alice, bob, 2_500)

	if got := balance(t, s, alice); got != 7_500 {
		t.Errorf("alice balance = %d, want 7500", got)
	}
	if got := balance(t, s, bob); got != 2_500 {
		t.Errorf("bob balance = %d, want 2500", got)
	}
	if got := balance(t, s, bank); got != -10_000 {
		t.Errorf("bank balance = %d, want -10000", got)
	}

	entries, err := s.ListEntries(ctx, alice.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Amount != 10_000 || entries[1].Amount != -2_500 {
		t.Errorf("unexpected alice entries: %+v", entries)
	}
	assertReconciled(t, s)
}

func TestInsufficientFundsRollsBack(t *testing.T) {
	s := newService(t)
	alice := mustAccount(t, s, "alice", false)
	bob := mustAccount(t, s, "bob", false)

	_, _, err := s.Transfer(ctx, ledger.TransferParams{
		IdempotencyKey: "k1", FromAccountID: alice.ID, ToAccountID: bob.ID, Amount: 1, Currency: "INR",
	})
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("err = %v, want ErrInsufficientFunds", err)
	}

	// The failed attempt must not have consumed the idempotency key.
	bank := mustAccount(t, s, "bank", true)
	mustTransfer(t, s, "fund", bank, alice, 5)
	mustTransfer(t, s, "k1", alice, bob, 1)
	assertReconciled(t, s)
}

func TestValidationAndLookupErrors(t *testing.T) {
	s := newService(t)
	alice := mustAccount(t, s, "alice", true)
	usd, err := s.CreateAccount(ctx, ledger.CreateAccountParams{Name: "usd", Currency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	missing := "00000000-0000-0000-0000-000000000000"

	cases := []struct {
		name string
		p    ledger.TransferParams
		want error
	}{
		{"no key", ledger.TransferParams{FromAccountID: alice.ID, ToAccountID: usd.ID, Amount: 1, Currency: "INR"}, ledger.ErrInvalidRequest},
		{"zero amount", ledger.TransferParams{IdempotencyKey: "a", FromAccountID: alice.ID, ToAccountID: usd.ID, Amount: 0, Currency: "INR"}, ledger.ErrInvalidRequest},
		{"same account", ledger.TransferParams{IdempotencyKey: "b", FromAccountID: alice.ID, ToAccountID: alice.ID, Amount: 1, Currency: "INR"}, ledger.ErrInvalidRequest},
		{"unknown account", ledger.TransferParams{IdempotencyKey: "c", FromAccountID: alice.ID, ToAccountID: missing, Amount: 1, Currency: "INR"}, ledger.ErrNotFound},
		{"currency mismatch", ledger.TransferParams{IdempotencyKey: "d", FromAccountID: alice.ID, ToAccountID: usd.ID, Amount: 1, Currency: "INR"}, ledger.ErrCurrencyMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := s.Transfer(ctx, tc.p); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestIdempotentReplayAndConflict(t *testing.T) {
	s := newService(t)
	bank := mustAccount(t, s, "bank", true)
	alice := mustAccount(t, s, "alice", false)

	p := ledger.TransferParams{IdempotencyKey: "pay-1", FromAccountID: bank.ID, ToAccountID: alice.ID, Amount: 500, Currency: "INR"}
	first, replayed, err := s.Transfer(ctx, p)
	if err != nil || replayed {
		t.Fatalf("first: replayed=%v err=%v", replayed, err)
	}
	second, replayed, err := s.Transfer(ctx, p)
	if err != nil || !replayed || second.ID != first.ID {
		t.Fatalf("replay: id=%s replayed=%v err=%v", second.ID, replayed, err)
	}
	if got := balance(t, s, alice); got != 500 {
		t.Fatalf("balance after replay = %d, want 500 (charged twice?)", got)
	}

	p.Amount = 999
	if _, _, err := s.Transfer(ctx, p); !errors.Is(err, ledger.ErrIdempotencyConflict) {
		t.Fatalf("err = %v, want ErrIdempotencyConflict", err)
	}
}

// Many clients retrying the same request at the same moment must produce
// exactly one transfer.
func TestConcurrentSameIdempotencyKey(t *testing.T) {
	s := newService(t)
	bank := mustAccount(t, s, "bank", true)
	alice := mustAccount(t, s, "alice", false)

	const n = 30
	var created, replays atomic.Int32
	ids := make(chan string, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr, replayed, err := s.Transfer(ctx, ledger.TransferParams{
				IdempotencyKey: "same-key", FromAccountID: bank.ID, ToAccountID: alice.ID, Amount: 100, Currency: "INR",
			})
			if err != nil {
				t.Errorf("transfer: %v", err)
				return
			}
			if replayed {
				replays.Add(1)
			} else {
				created.Add(1)
			}
			ids <- tr.ID
		}()
	}
	wg.Wait()
	close(ids)

	if created.Load() != 1 || replays.Load() != n-1 {
		t.Fatalf("created=%d replays=%d, want 1 and %d", created.Load(), replays.Load(), n-1)
	}
	first := <-ids
	for id := range ids {
		if id != first {
			t.Fatalf("got different transfer IDs %s and %s", first, id)
		}
	}
	if got := balance(t, s, alice); got != 100 {
		t.Fatalf("balance = %d, want 100", got)
	}
}

// Random transfers in both directions between a small set of accounts is the
// classic deadlock and lost-update scenario. Money must be conserved, no
// balance may go negative, and the ledger must reconcile.
func TestConcurrentTransfersPreserveInvariants(t *testing.T) {
	s := newService(t)
	bank := mustAccount(t, s, "bank", true)

	const (
		numAccounts = 5
		initial     = 1_000
		workers     = 20
		perWorker   = 40
	)
	accts := make([]ledger.Account, numAccounts)
	for i := range accts {
		accts[i] = mustAccount(t, s, fmt.Sprintf("user-%d", i), false)
		mustTransfer(t, s, fmt.Sprintf("fund-%d", i), bank, accts[i], initial)
	}

	var ok, insufficient atomic.Int32
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(w), 42))
			for i := range perWorker {
				from := r.IntN(numAccounts)
				to := (from + 1 + r.IntN(numAccounts-1)) % numAccounts
				_, _, err := s.Transfer(ctx, ledger.TransferParams{
					IdempotencyKey: fmt.Sprintf("w%d-%d", w, i),
					FromAccountID:  accts[from].ID,
					ToAccountID:    accts[to].ID,
					Amount:         int64(1 + r.IntN(300)),
					Currency:       "INR",
				})
				switch {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, ledger.ErrInsufficientFunds):
					insufficient.Add(1)
				default:
					t.Errorf("unexpected error: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	var total int64
	for _, a := range accts {
		b := balance(t, s, a)
		if b < 0 {
			t.Errorf("account %s went negative: %d", a.Name, b)
		}
		total += b
	}
	if total != numAccounts*initial {
		t.Errorf("money not conserved: total = %d, want %d", total, numAccounts*initial)
	}
	t.Logf("posted=%d rejected_insufficient=%d", ok.Load(), insufficient.Load())
	assertReconciled(t, s)
}

func TestReverse(t *testing.T) {
	s := newService(t)
	bank := mustAccount(t, s, "bank", true)
	alice := mustAccount(t, s, "alice", false)
	merchant := mustAccount(t, s, "merchant", false)

	mustTransfer(t, s, "fund", bank, alice, 1_000)
	payment := mustTransfer(t, s, "pay", alice, merchant, 400)

	refund, replayed, err := s.Reverse(ctx, payment.ID, "refund-1")
	if err != nil || replayed {
		t.Fatalf("reverse: replayed=%v err=%v", replayed, err)
	}
	if refund.ReversalOf == nil || *refund.ReversalOf != payment.ID || refund.FromAccountID != merchant.ID {
		t.Fatalf("unexpected refund: %+v", refund)
	}
	if got := balance(t, s, alice); got != 1_000 {
		t.Errorf("alice = %d, want 1000", got)
	}
	orig, _ := s.GetTransfer(ctx, payment.ID)
	if orig.Status != ledger.StatusReversed {
		t.Errorf("original status = %s, want reversed", orig.Status)
	}

	// Same key replays; a different key is rejected.
	again, replayed, err := s.Reverse(ctx, payment.ID, "refund-1")
	if err != nil || !replayed || again.ID != refund.ID {
		t.Fatalf("replay reverse: replayed=%v err=%v", replayed, err)
	}
	if _, _, err := s.Reverse(ctx, payment.ID, "refund-2"); !errors.Is(err, ledger.ErrAlreadyReversed) {
		t.Fatalf("err = %v, want ErrAlreadyReversed", err)
	}
	if _, _, err := s.Reverse(ctx, refund.ID, "refund-3"); !errors.Is(err, ledger.ErrInvalidRequest) {
		t.Fatalf("reversing a reversal: err = %v, want ErrInvalidRequest", err)
	}
	assertReconciled(t, s)
}

func TestReverseNeedsFunds(t *testing.T) {
	s := newService(t)
	bank := mustAccount(t, s, "bank", true)
	alice := mustAccount(t, s, "alice", false)
	merchant := mustAccount(t, s, "merchant", false)
	payout := mustAccount(t, s, "merchant-payout", false)

	mustTransfer(t, s, "fund", bank, alice, 500)
	payment := mustTransfer(t, s, "pay", alice, merchant, 500)
	mustTransfer(t, s, "settle", merchant, payout, 500) // merchant already settled out

	if _, _, err := s.Reverse(ctx, payment.ID, "refund"); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("err = %v, want ErrInsufficientFunds", err)
	}
	assertReconciled(t, s)
}

func TestReconcileDetectsDrift(t *testing.T) {
	pool := testutil.DB(t)
	s := ledger.New(pool)
	bank := mustAccount(t, s, "bank", true)
	alice := mustAccount(t, s, "alice", false)
	mustTransfer(t, s, "fund", bank, alice, 100)

	// Simulate a bug that updated a balance without writing entries.
	if _, err := pool.ExecContext(ctx, `UPDATE accounts SET balance = balance + 1 WHERE id = $1`, alice.ID); err != nil {
		t.Fatal(err)
	}
	rep, err := s.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || len(rep.BalanceMismatches) != 1 || rep.BalanceMismatches[0].AccountID != alice.ID {
		t.Fatalf("expected one mismatch for alice, got %+v", rep)
	}
}
