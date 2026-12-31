CREATE TABLE IF NOT EXISTS recon_metadata (
  singleton TINYINT PRIMARY KEY,
  schema_version INT UNSIGNED NOT NULL,
  installation VARBINARY(255) NOT NULL,
  epoch BIGINT UNSIGNED NOT NULL,
  manifest BINARY(32) NOT NULL,
  sequence BIGINT UNSIGNED NOT NULL,
  imported BINARY(32) NOT NULL
);

CREATE TABLE IF NOT EXISTS recon_rows (
  kind VARBINARY(24) NOT NULL,
  id BINARY(32) NOT NULL,
  member_id BINARY(32) NOT NULL,
  version BIGINT UNSIGNED NOT NULL,
  payload LONGBLOB NOT NULL,
  PRIMARY KEY (kind, id),
  INDEX by_member (member_id, kind, id)
);

CREATE TABLE IF NOT EXISTS recon_changes (
  id BINARY(32) PRIMARY KEY,
  digest BINARY(32) NOT NULL,
  sequence BIGINT UNSIGNED NOT NULL,
  UNIQUE KEY by_sequence (sequence)
);
