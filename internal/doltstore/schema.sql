CREATE TABLE IF NOT EXISTS wake_counter (
  singleton TINYINT PRIMARY KEY,
  generation BIGINT NOT NULL
);

INSERT INTO wake_counter (singleton, generation) VALUES (1, 0)
  ON DUPLICATE KEY UPDATE singleton=1;

CREATE TABLE IF NOT EXISTS wake_receipts (
  observer VARBINARY(48) NOT NULL,
  guid VARBINARY(64) NOT NULL,
  digest BINARY(32) NOT NULL,
  accepted_ns BIGINT NOT NULL,
  PRIMARY KEY (observer, guid),
  INDEX by_time (accepted_ns)
);

CREATE TABLE IF NOT EXISTS wake_dirty (
  host_id VARBINARY(48) NOT NULL,
  observer VARBINARY(48) NOT NULL,
  installation_id BIGINT NOT NULL,
  repository_id BIGINT NOT NULL,
  kind VARBINARY(5) NOT NULL,
  object_number BIGINT NOT NULL,
  generation BIGINT NOT NULL,
  first_pending_ns BIGINT NOT NULL,
  PRIMARY KEY (host_id, observer, installation_id, repository_id, kind, object_number)
);
