package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ravisharmahere/go-ledger/internal/api"
	"github.com/ravisharmahere/go-ledger/internal/ledger"
	"github.com/ravisharmahere/go-ledger/internal/testutil"
)

type client struct {
	t   *testing.T
	srv *httptest.Server
}

func (c client) do(method, path, idemKey string, body any) (*http.Response, map[string]any) {
	c.t.Helper()
	var buf io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		buf = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.srv.URL+path, buf)
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := c.srv.Client().Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func TestAPIEndToEnd(t *testing.T) {
	pool := testutil.DB(t)
	srv := httptest.NewServer(api.New(ledger.New(pool), slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	c := client{t: t, srv: srv}

	resp, bank := c.do("POST", "/v1/accounts", "", map[string]any{"name": "bank", "currency": "INR", "allow_negative": true})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create bank: %d %v", resp.StatusCode, bank)
	}
	_, alice := c.do("POST", "/v1/accounts", "", map[string]any{"name": "alice", "currency": "INR"})

	transfer := map[string]any{"from_account_id": bank["id"], "to_account_id": alice["id"], "amount": 2500, "currency": "INR"}

	resp, body := c.do("POST", "/v1/transfers", "", transfer)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing Idempotency-Key: got %d %v", resp.StatusCode, body)
	}

	resp, first := c.do("POST", "/v1/transfers", "abc", transfer)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("transfer: %d %v", resp.StatusCode, first)
	}
	resp, second := c.do("POST", "/v1/transfers", "abc", transfer)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Idempotent-Replayed") != "true" || second["id"] != first["id"] {
		t.Fatalf("replay: %d %v", resp.StatusCode, second)
	}

	transfer["amount"] = 1
	if resp, _ := c.do("POST", "/v1/transfers", "abc", transfer); resp.StatusCode != http.StatusConflict {
		t.Fatalf("idempotency conflict: got %d", resp.StatusCode)
	}

	over := map[string]any{"from_account_id": alice["id"], "to_account_id": bank["id"], "amount": 999_999, "currency": "INR"}
	if resp, b := c.do("POST", "/v1/transfers", "too-much", over); resp.StatusCode != http.StatusUnprocessableEntity || b["error"] != "insufficient_funds" {
		t.Fatalf("insufficient funds: got %d %v", resp.StatusCode, b)
	}

	_, acct := c.do("GET", "/v1/accounts/"+alice["id"].(string), "", nil)
	if acct["balance"].(float64) != 2500 {
		t.Fatalf("balance = %v, want 2500", acct["balance"])
	}

	resp, refund := c.do("POST", "/v1/transfers/"+first["id"].(string)+"/reverse", "refund-1", nil)
	if resp.StatusCode != http.StatusCreated || refund["reversal_of"] != first["id"] {
		t.Fatalf("reverse: %d %v", resp.StatusCode, refund)
	}

	resp, rep := c.do("GET", "/v1/reconciliation", "", nil)
	if resp.StatusCode != http.StatusOK || rep["ok"] != true {
		t.Fatalf("reconciliation: %d %v", resp.StatusCode, rep)
	}

	if resp, _ := c.do("GET", "/v1/accounts/not-a-uuid", "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bad id: got %d", resp.StatusCode)
	}
}
