CREATE TABLE idempotency_keys (
    key             TEXT        PRIMARY KEY,
    request_hash    BYTEA       NOT NULL,
    status          TEXT        NOT NULL DEFAULT 'in_progress'
                                CHECK (status IN ('in_progress', 'completed', 'failed')),

    -- The exact response to replay. BYTEA rather than JSONB, because JSONB
    -- would reorder keys and a replay should be byte-for-byte identical.
    response_status INTEGER,
    response_body   BYTEA,

    -- Lease: while locked_until is in the future, one request owns this key.
    -- If that process dies, the lease expires and a retry may take over.
    locked_until    TIMESTAMPTZ NOT NULL,
    -- Fencing token: incremented on each takeover, so a slow former owner
    -- cannot overwrite the result written by the new owner.
    attempt         INTEGER     NOT NULL DEFAULT 1,

    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    -- A key is finished if and only if it has a response to replay.
    CHECK ((status = 'in_progress') = (response_status IS NULL)),
    CHECK ((status = 'in_progress') = (response_body IS NULL))
);

CREATE TABLE payments (
    id              TEXT        PRIMARY KEY, -- Stripe PaymentIntent ID (pi_...)
    idempotency_key TEXT        NOT NULL UNIQUE REFERENCES idempotency_keys (key),
    amount          BIGINT      NOT NULL CHECK (amount > 0), -- smallest currency unit
    currency        TEXT        NOT NULL CHECK (currency ~ '^[a-z]{3}$'),
    status          TEXT        NOT NULL,    -- Stripe's status when created
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
