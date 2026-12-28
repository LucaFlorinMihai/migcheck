-- An update of every row blocks the writes of those rows until it commits.
UPDATE orders SET note = 'migrated';
