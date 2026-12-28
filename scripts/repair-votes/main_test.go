//go:build integration

package main

import (
	"context"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/0x3639/znn-sdk-go/embedded"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zenon-network/go-zenon/common/types"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/database"
)

func newVotesDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := database.RunMigrations(pool, "../../migrations", zap.NewNop()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	mustExec(t, pool, `TRUNCATE momentums, account_blocks, pillars, pillar_updates, projects, project_phases, votes, momentum_undo`)
	return pool
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func repair(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return repairVotes(ctx, tx) }); err != nil {
		t.Fatalf("repairVotes: %v", err)
	}
}

// addVote stores a vote by the pillar "p" and the block that received it.
// receiveHeight is the receiver's height in the contract's own chain.
func addVote(t *testing.T, pool *pgxpool.Pool, id string, momentum, receiveHeight int64, vote uint8, receiveData string) {
	t.Helper()
	data, err := embedded.Accelerator.EncodeFunction("VoteByName", []any{types.HexToHashPanic(votingID), "p", vote})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	const insert = `INSERT INTO account_blocks (hash, momentum_hash, momentum_timestamp, momentum_height,
		block_type, height, address, to_address, amount, data, method, paired_account_block)
		VALUES ($1, 'm', $2, $2, $3, $4, $5, $6, 0, $7, $8, $9)`
	mustExec(t, pool, insert, "send"+id, momentum, 2, 1, "voter", acceleratorAddress, hex.EncodeToString(data), "VoteByName", "receive"+id)
	mustExec(t, pool, insert, "receive"+id, momentum, 5, receiveHeight, acceleratorAddress, "", receiveData, "", "send"+id)
}

var votingID = strings.Repeat("ab", 32)

func addPillarAndOldVote(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	mustExec(t, pool, `INSERT INTO pillars (owner_address, producer_address, withdraw_address, name, rank,
		give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable, revoke_cooldown,
		revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums)
		VALUES ('owner', 'producer', 'withdraw', 'p', 0, 0, 0, false, 0, 0, 0, 0, 0)`)
	mustExec(t, pool, `INSERT INTO votes (momentum_hash, momentum_timestamp, momentum_height, voter_address, project_id, voting_id, vote)
		VALUES ('m', 1, 1, 'old', 'project', $1, 0)`, votingID)
}

func TestIntegration_RepairVotes_KeepsTheLastVoteOfAMomentum(t *testing.T) {
	pool := newVotesDB(t)
	addPillarAndOldVote(t, pool)
	// Stored in the opposite order of execution, all in one momentum. The last
	// one was rejected by the contract.
	addVote(t, pool, "c", 5, 12, 0, rejectedCallData)
	addVote(t, pool, "b", 5, 11, 2, "")
	addVote(t, pool, "a", 5, 10, 1, "")
	repair(t, pool)

	var count, vote int
	var voter string
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) OVER (), voter_address, vote FROM votes`).Scan(&count, &voter, &vote); err != nil {
		t.Fatalf("read votes: %v", err)
	}
	if count != 1 || voter != "owner" || vote != 2 {
		t.Errorf("got %d votes, voter %s, vote %d; want 1, owner, 2", count, voter, vote)
	}
}

func TestIntegration_RepairVotes_ClearsTheTableWithoutAcceptedVotes(t *testing.T) {
	pool := newVotesDB(t)
	addPillarAndOldVote(t, pool)
	addVote(t, pool, "a", 5, 10, 1, rejectedCallData)
	repair(t, pool)

	var count int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM votes`).Scan(&count); err != nil {
		t.Fatalf("count votes: %v", err)
	}
	if count != 0 {
		t.Errorf("%d votes left, want 0", count)
	}
}

func TestIntegration_RepairVotes_LeavesNoUndoEntries(t *testing.T) {
	pool := newVotesDB(t)
	mustExec(t, pool, `INSERT INTO momentums (height, hash, timestamp, tx_count, producer) VALUES (1, 'm1', 1, 0, 'p')`)
	if err := pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(context.Background(), `SELECT set_config('nom.undo_height', '2', true)`); err != nil {
			return err
		}
		_, err := tx.Exec(context.Background(), `INSERT INTO momentums (height, hash, timestamp, tx_count, producer) VALUES (2, 'm2', 2, 0, 'p')`)
		return err
	}); err != nil {
		t.Fatalf("journaled momentum: %v", err)
	}
	repair(t, pool)

	var tip, entries int
	if err := pool.QueryRow(context.Background(),
		`SELECT (SELECT MAX(height) FROM momentums), (SELECT COUNT(*) FROM momentum_undo)`).Scan(&tip, &entries); err != nil {
		t.Fatalf("read state: %v", err)
	}
	if tip != 1 || entries != 0 {
		t.Errorf("tip %d with %d undo entries, want 1 and 0", tip, entries)
	}
}
