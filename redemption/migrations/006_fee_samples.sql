-- UP
CREATE TABLE redemption_fee_samples (
 hash TEXT PRIMARY KEY, block_time INTEGER NOT NULL, fee BLOB, next_attempt INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX redemption_fee_samples_time ON redemption_fee_samples(block_time DESC,hash);
CREATE INDEX redemption_fee_samples_pending ON redemption_fee_samples(next_attempt,hash) WHERE fee IS NULL;
-- DOWN
DROP TABLE redemption_fee_samples;
