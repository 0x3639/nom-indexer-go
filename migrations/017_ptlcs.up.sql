-- migrations/017_ptlcs.up.sql
-- PTLC (point-time-locked contract) entries, indexed from account blocks. The
-- PTLC contract exists on go-zenon-v1 networks once the PTLC spork is active.
-- A PTLC is Created by the time-locked party, Unlocked (directly or by proxy)
-- with a signature for the point lock, or Reclaimed by the time-locked party
-- after expiry. An entry with the optional reclaim lock can only be reclaimed
-- with a signature for that lock.
CREATE TABLE IF NOT EXISTS ptlcs (
    id                    TEXT PRIMARY KEY,           -- creating send-block hash (64-hex)
    time_locked_address   TEXT   NOT NULL DEFAULT '', -- can Reclaim (sender)
    destination_address   TEXT   NOT NULL DEFAULT '', -- creation-time destination; all-zero address = any unlocker
    token_standard        TEXT   NOT NULL DEFAULT '',
    amount                BIGINT NOT NULL DEFAULT 0,
    expiration_timestamp  BIGINT NOT NULL DEFAULT 0,  -- Unix seconds
    point_type            SMALLINT NOT NULL DEFAULT 0,-- 0=Ed25519, 1=BIP340, 2=secp256k1 point
    point_lock            TEXT   NOT NULL DEFAULT '', -- hex-encoded
    reclaim_point_type    SMALLINT NOT NULL DEFAULT -1,-- -1 = no reclaim lock
    reclaim_point_lock    TEXT   NOT NULL DEFAULT '', -- hex-encoded
    status                SMALLINT NOT NULL DEFAULT 0,-- 0=active,1=unlocked,2=reclaimed
    signature             TEXT   NOT NULL DEFAULT '', -- hex-encoded, set on a signed settle
    creation_momentum_height    BIGINT NOT NULL DEFAULT 0,
    creation_momentum_timestamp BIGINT NOT NULL DEFAULT 0,
    settle_momentum_height      BIGINT NOT NULL DEFAULT 0, -- height of Unlock/Reclaim
    settle_momentum_timestamp   BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_ptlcs_time_locked ON ptlcs (time_locked_address);
CREATE INDEX IF NOT EXISTS idx_ptlcs_destination ON ptlcs (destination_address);
CREATE INDEX IF NOT EXISTS idx_ptlcs_status ON ptlcs (status);
