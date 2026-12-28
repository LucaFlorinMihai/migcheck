-- A concurrent index build lets reads and writes in.
CREATE INDEX CONCURRENTLY orders_customer_id_idx ON orders (customer_id);
