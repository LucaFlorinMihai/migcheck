-- A nullable column without a default changes only the catalog.
ALTER TABLE orders ADD COLUMN status text;
