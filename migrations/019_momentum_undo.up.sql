-- migrations/019_momentum_undo.up.sql
-- Undo log for chain reorganizations.
--
-- Near the chain tip the indexer sets nom.undo_height inside the per-momentum
-- transaction. While it is set, every row those transactions insert, update or
-- delete is journaled here, so rollback_momentums(target) can restore the exact
-- prior state (including running totals) when the node reorganizes. Writes made
-- outside that transaction (cron and cached-data loops) and during deep
-- catch-up leave the setting unset and are not journaled.
CREATE TABLE IF NOT EXISTS momentum_undo (
    id          BIGSERIAL PRIMARY KEY,
    height      BIGINT NOT NULL,
    table_name  TEXT   NOT NULL,
    op          TEXT   NOT NULL, -- INSERT | UPDATE | DELETE
    row_data    JSONB  NOT NULL  -- INSERT: the new row; UPDATE/DELETE: the old row
);
CREATE INDEX IF NOT EXISTS idx_momentum_undo_height ON momentum_undo (height);

CREATE OR REPLACE FUNCTION record_momentum_undo() RETURNS trigger AS $$
BEGIN
    INSERT INTO momentum_undo (height, table_name, op, row_data)
    VALUES (current_setting('nom.undo_height')::bigint, TG_TABLE_NAME, TG_OP,
            CASE WHEN TG_OP = 'INSERT' THEN to_jsonb(NEW) ELSE to_jsonb(OLD) END);
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

-- Serializes the transactions that write momentum data, until the caller's
-- transaction ends. Indexer.Backfill holds the same lock for its whole run.
-- Raises NM001 if the stored tip is not the expected momentum once the lock is
-- granted, because another process changed it in the meantime. An expected
-- height of 0 means an empty table.
CREATE OR REPLACE FUNCTION lock_momentum_tip(expected_height BIGINT, expected_hash TEXT) RETURNS void AS $$
DECLARE
    tip_height BIGINT;
    tip_hash   TEXT;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('nom_indexer.momentums'));
    SELECT height, hash INTO tip_height, tip_hash FROM momentums ORDER BY height DESC LIMIT 1;
    IF COALESCE(tip_height, 0) <> expected_height OR tip_hash <> expected_hash THEN
        RAISE EXCEPTION 'stored tip is momentum % (%), expected % (%)',
            tip_height, tip_hash, expected_height, expected_hash USING ERRCODE = 'NM001';
    END IF;
END;
$$ LANGUAGE plpgsql;

-- Reverts every journaled write above target_height, newest first. Raises when
-- the journal does not cover the whole range, so a partial rollback can never
-- be committed. Returns the number of momentums removed.
CREATE OR REPLACE FUNCTION rollback_momentums(target_height BIGINT) RETURNS BIGINT AS $$
DECLARE
    tip      BIGINT;
    covered  BIGINT;
    entry    RECORD;
    pk_match TEXT;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('nom_indexer.momentums'));
    SELECT MAX(height) INTO tip FROM momentums;
    IF tip IS NULL OR tip <= target_height THEN
        RETURN 0;
    END IF;

    SELECT COUNT(*) INTO covered FROM momentum_undo
    WHERE height > target_height AND table_name = 'momentums' AND op = 'INSERT';
    IF covered <> tip - target_height THEN
        RAISE EXCEPTION 'undo log covers % of the % momentums above height %',
            covered, tip - target_height, target_height;
    END IF;

    FOR entry IN SELECT * FROM momentum_undo WHERE height > target_height ORDER BY id DESC LOOP
        SELECT string_agg(format('t.%1$I = r.%1$I', a.attname), ' AND ') INTO pk_match
        FROM pg_index i
        JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
        WHERE i.indrelid = format('%I', entry.table_name)::regclass AND i.indisprimary;

        IF entry.op IN ('INSERT', 'UPDATE') THEN
            EXECUTE format('DELETE FROM %1$I t USING jsonb_populate_record(NULL::%1$I, $1) r WHERE %2$s',
                entry.table_name, pk_match) USING entry.row_data;
        END IF;
        IF entry.op IN ('UPDATE', 'DELETE') THEN
            EXECUTE format('INSERT INTO %1$I SELECT * FROM jsonb_populate_record(NULL::%1$I, $1)',
                entry.table_name) USING entry.row_data;
        END IF;
    END LOOP;

    DELETE FROM momentum_undo WHERE height > target_height;
    RETURN tip - target_height;
END;
$$ LANGUAGE plpgsql;

-- Rolls back every momentum the journal still covers. Repairs that write outside
-- the per-momentum transactions run this first: the journal holds copies of rows
-- from before the repair, and a later rollback would bring those back. What is
-- left is too old to be reorganized, and the indexer indexes the rest again.
-- Entries below a stretch indexed without the journal cannot be used any more, so
-- they are dropped.
CREATE OR REPLACE FUNCTION rollback_journaled_momentums() RETURNS BIGINT AS $$
DECLARE
    base    BIGINT;
    removed BIGINT;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('nom_indexer.momentums'));
    SELECT m.height INTO base FROM momentums m
    WHERE NOT EXISTS (
        SELECT 1 FROM momentum_undo u
        WHERE u.height = m.height AND u.table_name = 'momentums' AND u.op = 'INSERT')
    ORDER BY m.height DESC LIMIT 1;
    removed := rollback_momentums(COALESCE(base, 0));
    DELETE FROM momentum_undo;
    RETURN removed;
END;
$$ LANGUAGE plpgsql;

-- Journal every table the per-momentum transaction writes.
DO $$
DECLARE
    tbl TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY[
        'momentums', 'account_blocks', 'accounts', 'balances', 'tokens',
        'pillars', 'pillar_updates', 'sentinels', 'stakes', 'fusions', 'votes',
        'delegations', 'cumulative_rewards', 'reward_transactions',
        'token_mints', 'token_burns', 'swap_retrievals', 'htlcs', 'ptlcs'
    ] LOOP
        EXECUTE format(
            'CREATE TRIGGER momentum_undo_trg AFTER INSERT OR UPDATE OR DELETE ON %I
             FOR EACH ROW WHEN (current_setting(''nom.undo_height'', true) <> '''')
             EXECUTE FUNCTION record_momentum_undo()', tbl);
    END LOOP;
END;
$$;
