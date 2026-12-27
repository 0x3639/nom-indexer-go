// backfill-rewards rebuilds reward_transactions and cumulative_rewards from the
// account_blocks table.
//
// Run it once on a database written by an indexer older than the go-zenon-v1
// release: those versions recorded refunds from the reward contracts as rewards
// and missed the real payouts, which are minted by the token contract.
//
// Stop the indexer first. The rebuild replaces both tables in one transaction,
// so it can be repeated safely. It also rolls back the most recent momentums
// (those in the undo log), which the indexer indexes again when it starts.
//
// Usage:
//
//	DATABASE_PASSWORD=<password> go run ./scripts/backfill-rewards
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/0x3639/nom-indexer-go/internal/repository"
)

func main() {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, buildConnString())
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	written, err := repository.NewRewardRepository(pool).Rebuild(ctx)
	if err != nil {
		log.Fatalf("rebuild: %v", err)
	}
	log.Printf("done. reward_transactions rebuilt: %d", written)
}

func buildConnString() string {
	user := envOrDefault("DATABASE_USERNAME", "postgres")
	pass := envOrDefault("DATABASE_PASSWORD", "")
	host := envOrDefault("DATABASE_ADDRESS", "localhost")
	port := envOrDefault("DATABASE_PORT", "5432")
	db := envOrDefault("DATABASE_NAME", "nom_indexer")
	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable",
		user, pass, host, port, db)
}

func envOrDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
