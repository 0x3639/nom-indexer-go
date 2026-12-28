-- migrations/019_momentum_undo.down.sql
-- Dropping the trigger function cascades to the per-table triggers.
DROP FUNCTION IF EXISTS record_momentum_undo() CASCADE;
DROP FUNCTION IF EXISTS rollback_journaled_momentums();
DROP FUNCTION IF EXISTS rollback_momentums(BIGINT);
DROP FUNCTION IF EXISTS lock_momentum_tip(BIGINT, TEXT);
DROP TABLE IF EXISTS momentum_undo;
