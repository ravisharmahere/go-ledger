-- Core double-entry ledger schema.
--
-- Money is stored as BIGINT minor units (paise, cents). Never floats.
-- Every transfer writes exactly two entries whose signed amounts sum to zero.
-- accounts.balance is a denormalised running balance kept in the same
-- transaction as the entries; reconciliation re-derives it from entries.

CREATE TABLE accounts (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT        NOT NULL,
    currency        CHAR(3)     NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    balance         BIGINT      NOT NULL DEFAULT 0,
    allow_negative  BOOLEAN     NOT NULL DEFAULT FALSE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT balance_non_negative CHECK (allow_negative OR balance >= 0)
);

CREATE TABLE transfers (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key  TEXT        NOT NULL,
    request_hash     TEXT        NOT NULL,
    from_account_id  UUID        NOT NULL REFERENCES accounts (id),
    to_account_id    UUID        NOT NULL REFERENCES accounts (id),
    amount           BIGINT      NOT NULL CHECK (amount > 0),
    currency         CHAR(3)     NOT NULL,
    status           TEXT        NOT NULL DEFAULT 'posted' CHECK (status IN ('posted', 'reversed')),
    reversal_of      UUID        REFERENCES transfers (id),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT distinct_accounts CHECK (from_account_id <> to_account_id)
);

-- Idempotency: one transfer per client-supplied key.
CREATE UNIQUE INDEX transfers_idempotency_key_uq ON transfers (idempotency_key);
-- A transfer can be reversed at most once.
CREATE UNIQUE INDEX transfers_reversal_of_uq ON transfers (reversal_of) WHERE reversal_of IS NOT NULL;

CREATE TABLE entries (
    id           BIGSERIAL PRIMARY KEY,
    transfer_id  UUID        NOT NULL REFERENCES transfers (id),
    account_id   UUID        NOT NULL REFERENCES accounts (id),
    amount       BIGINT      NOT NULL CHECK (amount <> 0), -- negative = debit, positive = credit
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Keyset pagination of an account's statement.
CREATE INDEX entries_account_id_id_idx ON entries (account_id, id);
CREATE INDEX entries_transfer_id_idx ON entries (transfer_id);
