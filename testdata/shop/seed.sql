-- :rows is the number of rows of the volume being measured.
INSERT INTO customers (id, email)
SELECT g, 'customer' || g || '@example.com'
FROM generate_series(1, :rows) g;

INSERT INTO orders (id, customer_id, amount, note, created_at)
SELECT g, g, (g % 100000) / 100.0, 'order ' || g, timestamptz '2026-01-01 00:00:00+00' + g * interval '1 second'
FROM generate_series(1, :rows) g;
