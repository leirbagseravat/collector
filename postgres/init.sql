-- Demo schema seeded for the Go and Python services.

CREATE TABLE IF NOT EXISTS items (
    id          SERIAL PRIMARY KEY,
    name        TEXT NOT NULL,
    price_cents INTEGER NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS users (
    id         SERIAL PRIMARY KEY,
    email      TEXT NOT NULL UNIQUE,
    full_name  TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO items (name, price_cents) VALUES
    ('Widget',   1299),
    ('Gadget',   4999),
    ('Gizmo',     799),
    ('Doohickey', 2500)
ON CONFLICT DO NOTHING;

INSERT INTO users (email, full_name) VALUES
    ('ada@example.com',    'Ada Lovelace'),
    ('alan@example.com',   'Alan Turing'),
    ('grace@example.com',  'Grace Hopper')
ON CONFLICT DO NOTHING;
