-- A constraint added as NOT VALID and validated later does not scan under a blocking lock.
ALTER TABLE orders ADD CONSTRAINT orders_amount_not_negative CHECK (amount >= 0) NOT VALID;
ALTER TABLE orders VALIDATE CONSTRAINT orders_amount_not_negative;
