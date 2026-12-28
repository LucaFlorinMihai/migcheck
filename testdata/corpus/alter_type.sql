-- A new column type rewrites the table under a lock that blocks reads.
ALTER TABLE orders ALTER COLUMN id TYPE bigint;
