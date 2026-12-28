-- A plain index build blocks writes until it is done.
CREATE INDEX orders_customer_id_idx ON orders (customer_id);
