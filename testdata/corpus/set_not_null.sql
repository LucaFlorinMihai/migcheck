-- SET NOT NULL scans the whole table under a lock that blocks reads.
ALTER TABLE orders ALTER COLUMN note SET NOT NULL;
