package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0x3639/znn-sdk-go/embedded"
	"github.com/0x3639/znn-sdk-go/rpc_client"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zenon-network/go-zenon/common/types"
	"github.com/zenon-network/go-zenon/rpc/api"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/models"
	"github.com/0x3639/nom-indexer-go/internal/repository"
	"github.com/0x3639/nom-indexer-go/internal/webhooks"
)

// Indexer handles the indexing of blockchain data
type Indexer struct {
	activeClient atomic.Pointer[rpc_client.RpcClient]
	pool         *pgxpool.Pool
	repos        *repository.Repositories
	logger       *zap.Logger
	cron         CronConfig

	// Cached data from node
	pillars  []*models.Pillar
	pillarMu sync.RWMutex

	// Pillar name to owner address mapping
	pillarNameToOwner map[string]string

	// Channel to signal subscription restart needed (triggered by SDK reconnection callback)
	restartSubCh chan struct{}

	lastProgressAt atomic.Int64 // Unix seconds; updated by sync() and runSubscriptionSession on successful processMomentum

	// Watchdog state (Task 13). nodePool is nil for indexers built via
	// NewIndexerWithCron — the watchdog goroutine only launches when both
	// nodePool != nil AND watchdogCfg.Enabled.
	nodePool *NodePool

	syncStateMu       sync.RWMutex
	syncStateInternal *syncState

	watchdogCfg WatchdogConfigForIndexer

	// webhooks dispatches momentum.inserted / account_block.inserted
	// events to configured subscribers AFTER each per-momentum transaction
	// commits. nil when webhooks are disabled (the default), in which case
	// the emit path is a single nil check with zero further work.
	webhooks *webhooks.Dispatcher

	// clientFactory builds a fresh SDK client for a given URL. nil means
	// "use rpc_client.NewRpcClient" (production). Integration tests
	// override this to bypass the SDK's real WebSocket dial, which would
	// reject httptest URLs and try to connect to a non-existent WS
	// endpoint.
	clientFactory func(url string) (*rpc_client.RpcClient, error)
}

// CronConfig controls the periodic refresh of derived data (voting activity,
// token holder counts). Zero-valued durations fall back to sensible defaults.
type CronConfig struct {
	VotingActivityInterval time.Duration
	TokenHoldersInterval   time.Duration
}

// NewIndexer creates a new indexer instance with default cron intervals.
// Use NewIndexerWithCron to override.
func NewIndexer(client *rpc_client.RpcClient, pool *pgxpool.Pool, logger *zap.Logger) *Indexer {
	return NewIndexerWithCron(client, pool, logger, CronConfig{})
}

// NewIndexerWithCron creates an indexer with explicit cron intervals.
// Zero durations fall back to defaults inside the cron loop.
func NewIndexerWithCron(client *rpc_client.RpcClient, pool *pgxpool.Pool, logger *zap.Logger, cron CronConfig) *Indexer {
	i := &Indexer{
		pool:              pool,
		repos:             repository.NewRepositories(pool),
		logger:            logger,
		cron:              cron,
		pillarNameToOwner: make(map[string]string),
		restartSubCh:      make(chan struct{}, 1),
	}
	i.activeClient.Store(client)
	return i
}

// NewIndexerWithNodes constructs an Indexer with a node pool, enabling
// the watchdog goroutine (failover/failback + drift detection). The
// initial client must already be built from nodes[0].URL by the caller.
func NewIndexerWithNodes(
	pool *pgxpool.Pool,
	nodePool *NodePool,
	client *rpc_client.RpcClient,
	logger *zap.Logger,
	cron CronConfig,
	watchdog WatchdogConfigForIndexer,
) *Indexer {
	i := NewIndexerWithCron(client, pool, logger, cron)
	i.nodePool = nodePool
	i.syncStateInternal = newSyncState(nodePool.Len())
	i.watchdogCfg = watchdog
	return i
}

// AttachWebhooks builds and starts a webhook dispatcher for the given
// endpoints and stores it on the indexer. The dispatcher is stopped in
// Run's teardown. Pass an empty endpoints slice or never call this to
// leave webhooks disabled (the default). Callers own the config→Endpoint
// mapping so internal/indexer stays decoupled from internal/config,
// mirroring the toIndexerNodes pattern in cmd/indexer.
func (i *Indexer) AttachWebhooks(endpoints []webhooks.Endpoint, timeout time.Duration, maxRetries int) {
	// Defensively idempotent: a second call would overwrite i.webhooks,
	// orphaning the already-started dispatcher (goroutine leak). Mirror the
	// dispatcher's own hardened idempotent API and no-op instead.
	if i.webhooks != nil {
		i.logger.Warn("AttachWebhooks called more than once; ignoring duplicate, keeping existing dispatcher")
		return
	}
	d := webhooks.New(endpoints, timeout, maxRetries, i.logger)
	d.Start()
	i.webhooks = d
}

// client returns the currently-active SDK client. All RPC call sites
// must read through this accessor — the underlying value changes when
// the watchdog fails over to a different node.
func (i *Indexer) client() *rpc_client.RpcClient {
	return i.activeClient.Load()
}

// signalSubscriptionRestart signals that a subscription restart is needed
// Called by SDK's connection established callback after reconnection
func (i *Indexer) signalSubscriptionRestart() {
	select {
	case i.restartSubCh <- struct{}{}:
	default:
		// Channel already has a pending restart signal
	}
}

// registerCallbacks attaches SDK connection callbacks to the given
// client. Called from Run() for the initial client and from
// swapActiveClient for every replacement.
func (i *Indexer) registerCallbacks(c *rpc_client.RpcClient) {
	c.AddOnConnectionEstablishedCallback(func() {
		i.logger.Info("SDK connection established, signaling subscription restart")
		i.signalSubscriptionRestart()
	})
	c.AddOnConnectionLostCallback(func(err error) {
		i.logger.Warn("SDK connection lost, will auto-reconnect", zap.Error(err))
	})
}

// swapActiveClient builds a fresh SDK client for the given URL, registers
// callbacks, atomically replaces the active client, and schedules the
// old client's Stop after a 60-second grace (longer than withRetry's
// ~32s worst case so no in-flight RPC sees a closed client mid-call).
// Also signals the subscription loop to restart against the new client.
func (i *Indexer) swapActiveClient(url string) error {
	factory := i.clientFactory
	if factory == nil {
		factory = rpc_client.NewRpcClient
	}
	newClient, err := factory(url)
	if err != nil {
		return fmt.Errorf("build client for %q: %w", url, err)
	}
	i.registerCallbacks(newClient)
	old := i.activeClient.Swap(newClient)
	i.signalSubscriptionRestart()
	go func() {
		time.Sleep(60 * time.Second)
		if old != nil {
			old.Stop()
		}
	}()
	return nil
}

// StartupSwap forces the active client over to the given node idx during
// the synchronous startup phase. Unlike runtime failover, this does not
// require a prior chainIdentifier seed — the next watchdog tick will
// record the new genesis as canonical.
func (i *Indexer) StartupSwap(idx int) error {
	entry := i.nodePool.Entry(idx)
	if err := i.swapActiveClient(entry.URL); err != nil {
		return err
	}
	i.syncStateMu.Lock()
	i.syncStateInternal.activeIdx = idx
	now := time.Now().Unix()
	i.syncStateInternal.failedOverAt = &now
	i.syncStateMu.Unlock()
	return nil
}

// HealthSnapshot returns a copy of the current sync state for the
// indexer's /readyz handler. Safe for concurrent reads — held briefly
// under syncStateMu.
type HealthSnapshot struct {
	Ready     bool
	State     string // last classification
	NodeLabel string
	Drift     int64
}

// HealthSnapshot reports the watchdog's current health view. When the
// watchdog is disabled (no node pool wired) the result always reports
// Ready=true so legacy single-node deployments stay green.
func (i *Indexer) HealthSnapshot() HealthSnapshot {
	if i.nodePool == nil || i.syncStateInternal == nil {
		// Watchdog disabled — always ready.
		return HealthSnapshot{Ready: true, State: "watchdog_disabled"}
	}
	i.syncStateMu.RLock()
	defer i.syncStateMu.RUnlock()

	activeIdx := i.syncStateInternal.activeIdx
	st := i.syncStateInternal.streaks[activeIdx]
	threshold := i.watchdogCfg.UnhealthyStreak
	if threshold <= 0 {
		threshold = 2 // fallback to default
	}

	return HealthSnapshot{
		Ready:     st.unhealthy < threshold,
		State:     i.syncStateInternal.lastClass, // populated by runWatchdogTick
		NodeLabel: i.nodePool.Entry(activeIdx).Label,
		Drift:     i.syncStateInternal.lastDrift,
	}
}

// Run starts the indexer main loop. Run blocks until ctx is canceled, then
// waits for the bridge/cached-data background goroutines to exit before
// returning so callers can rely on a clean shutdown.
func (i *Indexer) Run(ctx context.Context) error {
	i.logger.Info("starting indexer")

	// Stop the webhook dispatcher on shutdown. Stop is idempotent and
	// safe even if an Emit races with it. Deferred here so it runs once
	// on every Run return path (ctx cancel, sync error, subscription end).
	if i.webhooks != nil {
		defer i.webhooks.Stop()
	}

	// Register SDK callbacks for connection events on the initial client.
	// The SDK handles reconnection automatically; we just need to restart
	// subscriptions. swapActiveClient re-registers callbacks on any
	// replacement client.
	i.registerCallbacks(i.client())

	votingInterval := i.cron.VotingActivityInterval
	if votingInterval <= 0 {
		votingInterval = 10 * time.Minute
	}
	tokenHoldersInterval := i.cron.TokenHoldersInterval
	if tokenHoldersInterval <= 0 {
		tokenHoldersInterval = 10 * time.Minute
	}

	i.lastProgressAt.Store(time.Now().Unix())

	// Run-scoped context so EVERY return path — ctx cancel, initial-sync
	// error (e.g. the fail-closed pillar prime), or subscription end — tears
	// down the background loops. They loop on runCtx, not the caller's ctx;
	// without this, returning an initial-sync error would block forever in
	// wg.Wait() (the loops would still hold a live context) and Run would
	// never surface the error to cmd/indexer for a fatal/restart.
	runCtx, cancel := context.WithCancel(ctx)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		i.runBridgeSyncLoop(runCtx, 1*time.Minute)
	}()
	go func() {
		defer wg.Done()
		i.runCachedDataSyncLoop(runCtx, 5*time.Minute)
	}()
	go func() {
		defer wg.Done()
		i.runCronLoop(runCtx, votingInterval, tokenHoldersInterval)
	}()
	if i.nodePool != nil && i.watchdogCfg.Enabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			i.runSyncWatchdogLoop(runCtx)
		}()
	}
	// defer is LIFO: register wg.Wait() first (runs last) and cancel second
	// (runs first) so the loops are canceled before we wait for them to exit.
	defer wg.Wait()
	defer cancel()

	// Initial sync to catch up to current height
	if err := i.sync(runCtx); err != nil {
		return fmt.Errorf("initial sync failed: %w", err)
	}

	// Subscribe to new momentums for real-time updates
	i.logger.Info("initial sync complete, starting real-time subscription")

	return i.runSubscriptionLoop(runCtx)
}

// sync performs the catch-up sync from last indexed height.
//
// The pillar cache is primed synchronously first, and fails CLOSED: catch-up
// does not begin until pillarNameToOwner is populated. Account-block handlers
// (delegation, pillar updates, VoteByName, ABI enrichment) resolve owners via
// that map, and on a fresh process it starts empty — there is no safe stale
// fallback, so indexing against an empty map would silently drop delegation
// rows and write fallback voter addresses. A transient pillar RPC failure is
// retried; if it still cannot populate, sync returns an error rather than
// catch up blind (startup aborts and restarts; a reconnect catch-up retries).
//
// The rest of the cached data (sentinels, accelerator projects, swap) is
// intentionally NOT refreshed here — it is owned by runCachedDataSyncLoop,
// which refreshes it immediately on startup and every few minutes thereafter.
// Refreshing all of it inline used to block the catch-up loop for as long as
// the slow "projects from accelerator" fetch took (observed multi-minute),
// during which no momentum was committed — long enough for the watchdog to
// read a false stall and fail over off a healthy node.
func (i *Indexer) sync(ctx context.Context) error {
	if err := withRetry(ctx, i.logger, "prime pillar cache", func() error {
		return i.updatePillarCache(ctx)
	}); err != nil {
		return fmt.Errorf("prime pillar cache before catch-up: %w", err)
	}

	height, err := i.catchUp(ctx)
	if err != nil {
		return err
	}
	i.logger.Info("sync complete", zap.Uint64("height", height))
	return nil
}

// catchUpBatchSize is the number of momentums requested per RPC call.
const catchUpBatchSize = 100

// catchUp indexes every momentum between the last committed height and the
// node's frontier, strictly in order, and returns the height reached. It is the
// only path that advances the indexed height: historical sync and live updates
// both go through it, so a height is never skipped or indexed twice.
//
// Each momentum must build on the one indexed before it, and the last one must
// be the node's frontier. If not, the chain reorganized, and the orphaned
// momentums are rolled back first.
//
// It stops short of the frontier, for the next notification or poll to go on,
// when the node's answers contradict each other or a second reorganization
// shows up. Nodes on different branches behind one URL would otherwise keep it
// rolling back and forth, or asking again, without a pause.
func (i *Indexer) catchUp(ctx context.Context) (uint64, error) {
	rolledBack := false
	// switchBranch reports whether to go on, from a tip on the node's branch.
	switchBranch := func(tip *models.Momentum) (bool, error) {
		if rolledBack {
			i.logger.Warn("chain reorganized again, waiting before following it", zap.Uint64("height", tip.Height))
			return false, nil
		}
		var err error
		rolledBack, err = i.rollbackReorg(ctx, tip)
		return rolledBack, err
	}

	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}

		var tip *models.Momentum
		if err := withRetry(ctx, i.logger, "GetLatest", func() error {
			m, err := i.repos.Momentum.GetLatest(ctx)
			if errors.Is(err, pgx.ErrNoRows) {
				m, err = &models.Momentum{}, nil // empty database: start at genesis (height 1)
			}
			tip = m
			return err
		}); err != nil {
			return 0, fmt.Errorf("failed to get latest indexed momentum: %w", err)
		}

		var frontierHeight uint64
		var frontierHash string
		if err := withRetry(ctx, i.logger, "GetFrontierMomentum", func() error {
			m, err := i.client().LedgerApi.GetFrontierMomentum()
			if err != nil {
				return err
			}
			if m.Momentum != nil { // nil: the node has no momentum yet, so it is at height 0
				frontierHeight, frontierHash = m.Height, m.Hash.String()
			}
			return nil
		}); err != nil {
			return 0, fmt.Errorf("failed to get frontier momentum: %w", err)
		}

		if tip.Height >= frontierHeight {
			if tip.Height > frontierHeight || tip.Height == 0 || tip.Hash == frontierHash {
				return tip.Height, nil
			}
			// The node switched to a branch of the same length.
			if ok, err := switchBranch(tip); err != nil {
				return 0, err
			} else if !ok {
				return tip.Height, nil
			}
			continue
		}

		startHeight := tip.Height + 1
		var momentums *api.MomentumList
		if err := withRetry(ctx, i.logger, "GetMomentumsByHeight", func() error {
			m, err := i.client().LedgerApi.GetMomentumsByHeight(startHeight, catchUpBatchSize)
			if err != nil {
				return err
			}
			if len(m.List) == 0 {
				return fmt.Errorf("node returned no momentums at height %d below its frontier %d", startHeight, frontierHeight)
			}
			momentums = m
			return nil
		}); err != nil {
			return 0, fmt.Errorf("failed to get momentums at height %d: %w", startHeight, err)
		}

		for _, m := range momentums.List {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if m.Height != tip.Height+1 {
				return 0, fmt.Errorf("node returned momentum %d, expected %d", m.Height, tip.Height+1)
			}
			if tip.Height > 0 && m.PreviousHash.String() != tip.Hash {
				if ok, err := switchBranch(tip); err != nil {
					return 0, err
				} else if !ok {
					return tip.Height, nil
				}
				break // reload the tip and refetch from there
			}

			i.logger.Info("processing momentum",
				zap.Uint64("height", m.Height),
				zap.Int("txCount", len(m.Content)))

			opts := processOptions{journal: m.Height+undoWindow > frontierHeight, extendsTip: true}
			tipMoved := false
			if err := withRetry(ctx, i.logger, "processMomentum", func() error {
				err := i.processMomentum(ctx, m, opts)
				if errors.Is(err, errTipMoved) {
					tipMoved = true
					return nil
				}
				return err
			}); err != nil {
				return 0, fmt.Errorf("failed to process momentum %d: %w", m.Height, err)
			}
			if tipMoved {
				i.logger.Info("stored tip changed, reloading it", zap.Uint64("height", m.Height))
				break
			}
			i.lastProgressAt.Store(time.Now().Unix())
			tip = &models.Momentum{Height: m.Height, Hash: m.Hash.String()}
		}
	}
}

// runSubscriptionLoop manages the momentum subscription lifecycle
// The SDK handles connection/reconnection; this loop handles subscription lifecycle
func (i *Indexer) runSubscriptionLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Run a subscription session
		err := i.runSubscriptionSession(ctx)

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if err != nil {
			i.logger.Warn("subscription session ended", zap.Error(err))
		}

		// Do a catch-up sync before restarting subscription to ensure we haven't missed blocks
		i.logger.Info("performing catch-up sync before resubscribing")
		if err := i.sync(ctx); err != nil {
			i.logger.Warn("catch-up sync failed", zap.Error(err))
			// Wait a bit before retrying
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
	}
}

// livePollInterval is how often a subscription session checks for new momentums
// without having been notified. Nodes drop notifications for slow subscribers
// (go-zenon-v1 does so silently), so notifications alone cannot be relied on.
const livePollInterval = 30 * time.Second

// runSubscriptionSession follows the chain tip for the lifetime of one
// subscription. A notification only says that something changed; what to index
// is always decided by catchUp, from the last committed height.
//
// Returns when the session ends (by error, channel close, or SDK reconnection).
func (i *Indexer) runSubscriptionSession(ctx context.Context) error {
	// Drain any pending restart signals before subscribing
	select {
	case <-i.restartSubCh:
	default:
	}

	// Create subscription to momentums
	sub, momentumCh, err := i.client().SubscriberApi.ToMomentums(ctx)
	if err != nil {
		return fmt.Errorf("failed to subscribe to momentums: %w", err)
	}
	defer sub.Unsubscribe()

	i.logger.Info("subscribed to momentums")

	poll := time.NewTicker(livePollInterval)
	defer poll.Stop()

	for {
		// Runs right after subscribing too, picking up momentums produced
		// between the previous catch-up and the subscription.
		if _, err := i.catchUp(ctx); err != nil {
			return fmt.Errorf("catch up to frontier: %w", err)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-i.restartSubCh:
			// SDK reconnected; need to create new subscription on new connection
			i.logger.Info("restart signal received, ending subscription session to resubscribe")
			return nil

		case err := <-sub.Err():
			if err == nil { // the client itself was closed (node failover)
				return errors.New("momentum subscription ended: client closed")
			}
			return fmt.Errorf("momentum subscription ended: %w", err)

		case <-poll.C:

		case momentums, ok := <-momentumCh:
			if !ok {
				return fmt.Errorf("momentum subscription channel closed")
			}
			for _, m := range momentums {
				i.logger.Debug("received new momentum", zap.Uint64("height", m.Height))
			}
		}
	}
}

// updatePillarCache fetches the pillar set and publishes the in-memory pillar
// snapshot and name->owner map.
//
// It is separated from updateCachedData so it can be primed synchronously
// before catch-up. Several account-block handlers — delegation, pillar
// updates, VoteByName, and ABI enrichment — resolve owners through
// pillarNameToOwner via getPillarOwnerAddress; processing momentums against an
// empty map silently drops delegation rows, writes fallback voter addresses,
// and skips pillarOwner enrichment. Unlike the sentinel/accelerator/swap work
// in updateCachedData, this is a single fast call, so gating catch-up on it
// does not reintroduce the startup-stall it was split out to avoid.
func (i *Indexer) updatePillarCache(ctx context.Context) error {
	i.logger.Info("updateCachedData: fetching pillars")
	pillarList, err := i.client().PillarApi.GetAll(0, 200)
	if err != nil {
		return fmt.Errorf("failed to get pillars: %w", err)
	}

	// Build pillar state and run DB upserts outside the lock; only hold the
	// write lock briefly to publish the new snapshot.
	pillars := make([]*models.Pillar, 0, len(pillarList.List))
	nameToOwner := make(map[string]string, len(pillarList.List))
	for _, p := range pillarList.List {
		weight := safeBigIntToInt64(p.Weight, i.logger,
			"pillar weight overflow",
			zap.String("name", p.Name),
			zap.String("owner", p.OwnerAddress.String()))
		pillar := &models.Pillar{
			OwnerAddress:                 p.OwnerAddress.String(),
			ProducerAddress:              p.ProducerAddress.String(),
			WithdrawAddress:              p.WithdrawAddress.String(),
			Name:                         p.Name,
			Rank:                         int(p.Rank),
			GiveMomentumRewardPercentage: int16(p.GiveMomentumRewardPercentage),
			GiveDelegateRewardPercentage: int16(p.GiveDelegateRewardPercentage),
			IsRevocable:                  p.IsRevocable,
			RevokeCooldown:               int(p.RevokeCooldown),
			RevokeTimestamp:              p.RevokeTimestamp,
			Weight:                       weight,
			EpochProducedMomentums:       int16(p.CurrentStats.ProducedMomentums),
			EpochExpectedMomentums:       int16(p.CurrentStats.ExpectedMomentums),
		}
		pillars = append(pillars, pillar)
		nameToOwner[p.Name] = p.OwnerAddress.String()

		if err := i.repos.Pillar.Upsert(ctx, pillar); err != nil {
			i.logger.Warn("failed to upsert pillar", zap.String("name", p.Name), zap.Error(err))
		}
	}

	i.pillarMu.Lock()
	i.pillars = pillars
	i.pillarNameToOwner = nameToOwner
	i.pillarMu.Unlock()

	i.logger.Info("updateCachedData: pillars done", zap.Int("count", len(pillarList.List)))
	return nil
}

// updateCachedData refreshes pillars, sentinels, accelerator projects and swap
// data. It is driven by runCachedDataSyncLoop (immediately on startup, then on
// a timer). Momentum catch-up does not wait on it beyond the pillar cache,
// which sync() primes directly via updatePillarCache.
func (i *Indexer) updateCachedData(ctx context.Context) error {
	i.logger.Info("updateCachedData: starting")

	if err := i.updatePillarCache(ctx); err != nil {
		return err
	}

	// Update sentinels with pagination
	i.logger.Info("updateCachedData: fetching sentinels")
	sentinelCount := 0
	sentinelPageIndex := uint32(0)
	sentinelPageSize := uint32(10)

	for {
		sentinelList, err := i.client().SentinelApi.GetAllActive(sentinelPageIndex, sentinelPageSize)
		if err != nil {
			i.logger.Warn("failed to get sentinels", zap.Error(err))
			break
		}

		if len(sentinelList.List) == 0 {
			break
		}

		for _, s := range sentinelList.List {
			sentinel := &models.Sentinel{
				Owner:                 s.Owner.String(),
				RegistrationTimestamp: s.RegistrationTimestamp,
				IsRevocable:           s.IsRevocable,
				RevokeCooldown:        fmt.Sprintf("%d", s.RevokeCooldown),
				Active:                s.Active,
			}
			if err := i.repos.Sentinel.Upsert(ctx, sentinel); err != nil {
				i.logger.Warn("failed to upsert sentinel", zap.String("owner", s.Owner.String()), zap.Error(err))
			}
			sentinelCount++
		}

		if len(sentinelList.List) < int(sentinelPageSize) {
			break
		}
		sentinelPageIndex++
	}

	i.logger.Info("updateCachedData: sentinels done", zap.Int("count", sentinelCount))

	// Update projects with pagination
	i.logger.Info("updateCachedData: fetching projects from accelerator")
	projectCount := 0
	phaseCount := 0
	projectPageIndex := uint32(0)
	projectPageSize := uint32(10)

	for {
		projectList, err := i.client().AcceleratorApi.GetAll(projectPageIndex, projectPageSize)
		if err != nil {
			i.logger.Warn("failed to get projects", zap.Error(err))
			break
		}

		if len(projectList.List) == 0 {
			break
		}

		for _, p := range projectList.List {
			votingID := i.getVotingID(p.Id.String())

			yesVotes := int16(0)
			noVotes := int16(0)
			totalVotes := int16(0)
			if p.Votes != nil {
				yesVotes = int16(p.Votes.Yes)
				noVotes = int16(p.Votes.No)
				totalVotes = int16(p.Votes.Total)
			}

			znnFundsNeeded := safeBigIntToInt64(p.ZnnFundsNeeded, i.logger,
				"project znn_funds_needed overflow",
				zap.String("projectID", p.Id.String()))
			qsrFundsNeeded := safeBigIntToInt64(p.QsrFundsNeeded, i.logger,
				"project qsr_funds_needed overflow",
				zap.String("projectID", p.Id.String()))

			project := &models.Project{
				ID:                  p.Id.String(),
				VotingID:            votingID,
				Owner:               p.Owner.String(),
				Name:                p.Name,
				Description:         p.Description,
				URL:                 p.Url,
				ZnnFundsNeeded:      znnFundsNeeded,
				QsrFundsNeeded:      qsrFundsNeeded,
				CreationTimestamp:   p.CreationTimestamp,
				LastUpdateTimestamp: p.LastUpdateTimestamp,
				Status:              int16(p.Status),
				YesVotes:            yesVotes,
				NoVotes:             noVotes,
				TotalVotes:          totalVotes,
			}
			if err := i.repos.Project.Upsert(ctx, project); err != nil {
				i.logger.Warn("failed to upsert project", zap.String("id", p.Id.String()), zap.Error(err))
			}
			projectCount++

			// Update phases from in-place data
			for _, phase := range p.Phases {
				if phase.Phase == nil {
					continue
				}
				phaseVotingID := i.getVotingID(phase.Phase.Id.String())

				phaseYesVotes := int16(0)
				phaseNoVotes := int16(0)
				phaseTotalVotes := int16(0)
				if phase.Votes != nil {
					phaseYesVotes = int16(phase.Votes.Yes)
					phaseNoVotes = int16(phase.Votes.No)
					phaseTotalVotes = int16(phase.Votes.Total)
				}

				phaseZnnFundsNeeded := safeBigIntToInt64(phase.Phase.ZnnFundsNeeded, i.logger,
					"phase znn_funds_needed overflow",
					zap.String("phaseID", phase.Phase.Id.String()))
				phaseQsrFundsNeeded := safeBigIntToInt64(phase.Phase.QsrFundsNeeded, i.logger,
					"phase qsr_funds_needed overflow",
					zap.String("phaseID", phase.Phase.Id.String()))

				projectPhase := &models.ProjectPhase{
					ID:                phase.Phase.Id.String(),
					ProjectID:         p.Id.String(),
					VotingID:          phaseVotingID,
					Name:              phase.Phase.Name,
					Description:       phase.Phase.Description,
					URL:               phase.Phase.Url,
					ZnnFundsNeeded:    phaseZnnFundsNeeded,
					QsrFundsNeeded:    phaseQsrFundsNeeded,
					CreationTimestamp: phase.Phase.CreationTimestamp,
					AcceptedTimestamp: phase.Phase.AcceptedTimestamp,
					Status:            int16(phase.Phase.Status),
					YesVotes:          phaseYesVotes,
					NoVotes:           phaseNoVotes,
					TotalVotes:        phaseTotalVotes,
				}
				if err := i.repos.ProjectPhase.Upsert(ctx, projectPhase); err != nil {
					i.logger.Warn("failed to upsert project phase", zap.String("id", phase.Phase.Id.String()), zap.Error(err))
				}
				phaseCount++
			}
		}

		if len(projectList.List) < int(projectPageSize) {
			break
		}
		projectPageIndex++
	}

	// Votes are indexed live but projects and phases only appear here, so a
	// vote cast shortly after creation is stored before its target is known.
	if linked, err := i.repos.Vote.LinkUnresolved(ctx); err != nil {
		i.logger.Warn("failed to link votes to projects", zap.Error(err))
	} else if linked > 0 {
		i.logger.Info("linked votes to projects", zap.Int64("votes", linked))
	}

	i.logger.Info("updateCachedData: projects done", zap.Int("projects", projectCount), zap.Int("phases", phaseCount))

	// Snapshot remaining legacy genesis-swap balances.
	i.syncSwapAssets(ctx)

	i.logger.Info("updateCachedData: complete")
	return nil
}

// syncSwapAssets snapshots the remaining unswapped legacy genesis balances.
//
// SwapApi.GetAssets() returns map[types.Hash]*embedded.SwapAssetEntrySimple
// keyed by keyIdHash, each entry exposing Znn/Qsr (*big.Int). We upsert one
// swap_assets row per keyIdHash with the current remaining balances. Failures
// are logged and skipped so a swap RPC error doesn't abort the cached-data
// refresh.
func (i *Indexer) syncSwapAssets(ctx context.Context) {
	assets, err := i.client().SwapApi.GetAssets()
	if err != nil {
		i.logger.Warn("swap sync: GetAssets failed", zap.Error(err))
		return
	}
	now := time.Now().Unix()
	for keyIDHash, entry := range assets {
		if entry == nil {
			continue
		}
		znn := safeBigIntToInt64(entry.Znn, i.logger, "swap asset znn overflow",
			zap.String("keyIdHash", keyIDHash.String()))
		qsr := safeBigIntToInt64(entry.Qsr, i.logger, "swap asset qsr overflow",
			zap.String("keyIdHash", keyIDHash.String()))
		if err := i.repos.Swap.UpsertAsset(ctx, &models.SwapAsset{
			KeyIDHash:            keyIDHash.String(),
			Znn:                  znn,
			Qsr:                  qsr,
			LastUpdatedTimestamp: now,
		}); err != nil {
			i.logger.Warn("swap sync: upsert asset failed",
				zap.String("keyIdHash", keyIDHash.String()), zap.Error(err))
		}
	}
	i.logger.Info("swap sync: assets snapshot complete", zap.Int("count", len(assets)))
}

// runCachedDataSyncLoop runs cached data sync (pillars, sentinels, projects) on a separate schedule
func (i *Indexer) runCachedDataSyncLoop(ctx context.Context, interval time.Duration) {
	i.logger.Info("starting cached data sync loop", zap.Duration("interval", interval))

	// Run immediately on startup
	if err := i.updateCachedData(ctx); err != nil {
		i.logger.Warn("cached data sync: initial sync failed", zap.Error(err))
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			i.logger.Info("cached data sync loop stopped")
			return
		case <-ticker.C:
			if err := i.updateCachedData(ctx); err != nil {
				i.logger.Warn("cached data sync: failed", zap.Error(err))
			}
		}
	}
}

// runBridgeSyncLoop runs bridge data sync on a separate schedule
func (i *Indexer) runBridgeSyncLoop(ctx context.Context, interval time.Duration) {
	i.logger.Info("starting bridge sync loop", zap.Duration("interval", interval))

	// Run immediately on startup
	i.syncBridgeData(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			i.logger.Info("bridge sync loop stopped")
			return
		case <-ticker.C:
			i.syncBridgeData(ctx)
		}
	}
}

// syncBridgeData syncs wrap and unwrap token requests from the bridge.
// Bridge configuration (networks, admin, guardians, orchestrator + security
// info) is also pulled here on a best-effort basis.
func (i *Indexer) syncBridgeData(ctx context.Context) {
	i.logger.Info("bridge sync: starting")

	if err := i.updateBridgeWrapRequests(ctx); err != nil {
		i.logger.Warn("bridge sync: failed to update wrap requests", zap.Error(err))
	}

	if err := i.updateBridgeUnwrapRequests(ctx); err != nil {
		i.logger.Warn("bridge sync: failed to update unwrap requests", zap.Error(err))
	}

	if err := i.updateBridgeConfig(ctx); err != nil {
		i.logger.Warn("bridge sync: failed to update bridge config", zap.Error(err))
	}

	i.logger.Info("bridge sync: complete")
}

// updateBridgeConfig refreshes the cached bridge configuration tables by
// pulling GetBridgeInfo / GetSecurityInfo / GetOrchestratorInfo / GetAllNetworks
// from the SDK and upserting them. Any individual sub-step failure is
// non-fatal so partial config still lands.
func (i *Indexer) updateBridgeConfig(ctx context.Context) error {
	now := time.Now().Unix()

	if info, err := i.client().BridgeApi.GetBridgeInfo(); err != nil {
		i.logger.Warn("bridge config: GetBridgeInfo failed", zap.Error(err))
	} else if info != nil {
		if err := i.repos.BridgeConfig.UpsertAdmin(ctx, &models.BridgeAdmin{
			Administrator:              info.Administrator.String(),
			CompressedTssECDSAPubKey:   info.CompressedTssECDSAPubKey,
			DecompressedTssECDSAPubKey: info.DecompressedTssECDSAPubKey,
			AllowKeyGen:                info.AllowKeyGen,
			Halted:                     info.Halted,
			UnhaltedAt:                 int64(info.UnhaltedAt),
			UnhaltDurationInMomentums:  int64(info.UnhaltDurationInMomentums),
			TssNonce:                   int64(info.TssNonce),
			Metadata:                   info.Metadata,
			LastUpdatedTimestamp:       now,
		}); err != nil {
			i.logger.Warn("bridge config: upsert admin failed", zap.Error(err))
		}
	}

	// Captured from GetSecurityInfo for the time-challenge loop below so we
	// don't issue a second RPC. Zero if security info is unavailable.
	var softDelay, adminDelay uint64
	if sec, err := i.client().BridgeApi.GetSecurityInfo(); err != nil {
		i.logger.Warn("bridge config: GetSecurityInfo failed", zap.Error(err))
	} else if sec != nil {
		softDelay = sec.SoftDelay
		adminDelay = sec.AdministratorDelay
		if err := i.repos.BridgeConfig.UpsertSecurityInfo(ctx, &models.BridgeSecurityInfo{
			AdministratorDelay:   int64(sec.AdministratorDelay),
			SoftDelay:            int64(sec.SoftDelay),
			LastUpdatedTimestamp: now,
		}); err != nil {
			i.logger.Warn("bridge config: upsert security failed", zap.Error(err))
		}

		// Upsert nominated and accepted guardians from the security info.
		nominated := make(map[string]bool, len(sec.Guardians))
		for _, addr := range sec.Guardians {
			nominated[addr.String()] = true
		}
		voted := make(map[string]bool, len(sec.GuardiansVotes))
		for _, addr := range sec.GuardiansVotes {
			voted[addr.String()] = true
		}
		// Union of both sets — any address that appears anywhere is current.
		seen := make(map[string]bool, len(nominated)+len(voted))
		for addr := range nominated {
			seen[addr] = true
		}
		for addr := range voted {
			seen[addr] = true
		}
		for addr := range seen {
			if err := i.repos.BridgeConfig.UpsertGuardian(ctx, &models.BridgeGuardian{
				Address:              addr,
				Nominated:            nominated[addr],
				Accepted:             voted[addr],
				LastUpdatedTimestamp: now,
			}); err != nil {
				i.logger.Warn("bridge config: upsert guardian failed",
					zap.String("address", addr), zap.Error(err))
			}
		}
		// Anything not refreshed in this pass is treated as no longer active.
		if err := i.repos.BridgeConfig.MarkGuardiansAbsent(ctx, now); err != nil {
			i.logger.Warn("bridge config: mark absent guardians failed", zap.Error(err))
		}
	}

	if orch, err := i.client().BridgeApi.GetOrchestratorInfo(); err != nil {
		i.logger.Warn("bridge config: GetOrchestratorInfo failed", zap.Error(err))
	} else if orch != nil {
		if err := i.repos.BridgeConfig.UpsertOrchestratorInfo(ctx, &models.BridgeOrchestratorInfo{
			WindowSize:              int64(orch.WindowSize),
			KeyGenThreshold:         int(orch.KeyGenThreshold),
			ConfirmationsToFinality: int(orch.ConfirmationsToFinality),
			EstimatedMomentumTime:   int(orch.EstimatedMomentumTime),
			AllowKeyGenHeight:       int64(orch.AllowKeyGenHeight),
			LastUpdatedTimestamp:    now,
		}); err != nil {
			i.logger.Warn("bridge config: upsert orchestrator failed", zap.Error(err))
		}
	}

	// Paginate through bridge networks; each network carries its TokenPairs.
	pageSize := uint32(50)
	pageIndex := uint32(0)
	for {
		list, err := i.client().BridgeApi.GetAllNetworks(pageIndex, pageSize)
		if err != nil {
			i.logger.Warn("bridge config: GetAllNetworks failed",
				zap.Uint32("page", pageIndex), zap.Error(err))
			break
		}
		if list == nil || len(list.List) == 0 {
			break
		}
		for _, n := range list.List {
			if err := i.repos.BridgeConfig.UpsertNetwork(ctx, &models.BridgeNetwork{
				NetworkClass:         int(n.NetworkClass),
				ChainID:              int(n.ChainId),
				Name:                 n.Name,
				ContractAddress:      n.ContractAddress,
				Metadata:             n.Metadata,
				LastUpdatedTimestamp: now,
			}); err != nil {
				i.logger.Warn("bridge config: upsert network failed",
					zap.String("name", n.Name), zap.Error(err))
				continue
			}
			for _, tp := range n.TokenPairs {
				minAmt := safeBigIntToInt64(tp.MinAmount, i.logger,
					"bridge token pair min_amount overflow",
					zap.String("network", n.Name),
					zap.String("token", tp.TokenStandard.String()))
				if err := i.repos.BridgeConfig.UpsertNetworkToken(ctx, &models.BridgeNetworkToken{
					NetworkClass:  int(n.NetworkClass),
					ChainID:       int(n.ChainId),
					TokenStandard: tp.TokenStandard.String(),
					TokenAddress:  tp.TokenAddress,
					Bridgeable:    tp.Bridgeable,
					Redeemable:    tp.Redeemable,
					Owned:         tp.Owned,
					MinAmount:     minAmt,
					FeePercentage: int(tp.FeePercentage),
					RedeemDelay:   int(tp.RedeemDelay),
					Metadata:      tp.Metadata,
				}); err != nil {
					i.logger.Warn("bridge config: upsert network token failed",
						zap.String("network", n.Name),
						zap.String("token", tp.TokenStandard.String()),
						zap.Error(err))
				}
			}
		}
		if len(list.List) < int(pageSize) {
			break
		}
		pageIndex++
	}

	// Time challenges: pending delay windows for security-sensitive bridge
	// methods. The set is authoritative — challenges vanish when executed or
	// expired — so prune rows not in the latest list.
	if tcl, err := i.client().BridgeApi.GetTimeChallengesInfo(); err != nil {
		i.logger.Warn("bridge config: GetTimeChallengesInfo failed", zap.Error(err))
	} else if tcl != nil {
		keep := make([]string, 0, len(tcl.List))
		for _, tc := range tcl.List {
			delay := int64(softDelay)
			switch tc.MethodName {
			case "ChangeAdministrator", "NominateGuardians":
				delay = int64(adminDelay)
			}
			// First executable height is start+delay+1: go-zenon rejects while
			// start+delay >= currentHeight (ErrTimeChallengeNotDue, common.go),
			// so the action only passes once currentHeight > start+delay. Store
			// end_height as that first executable height so "ready when
			// current_height >= end_height" is exact.
			if err := i.repos.BridgeConfig.UpsertTimeChallenge(ctx, &models.BridgeTimeChallenge{
				MethodName:           tc.MethodName,
				ParamsHash:           tc.ParamsHash.String(),
				ChallengeStartHeight: int64(tc.ChallengeStartHeight),
				Delay:                delay,
				EndHeight:            int64(tc.ChallengeStartHeight) + delay + 1,
				LastUpdatedTimestamp: now,
			}); err != nil {
				i.logger.Warn("bridge config: upsert time challenge failed", zap.Error(err))
				continue
			}
			keep = append(keep, tc.MethodName)
		}
		if err := i.repos.BridgeConfig.DeleteTimeChallengesNotIn(ctx, keep); err != nil {
			i.logger.Warn("bridge config: prune time challenges failed", zap.Error(err))
		}
	}

	return nil
}

// updateBridgeWrapRequests fetches and stores wrap token requests from the bridge.
// API returns newest-first. We page back until we reach the stop height:
// - Stop height = oldest unfinalized TX height (if any unfinalized exist)
// - Stop height = newest known TX height (if all are finalized)
// - Stop height = 0 means fetch all (no wrap requests in DB yet)
func (i *Indexer) updateBridgeWrapRequests(ctx context.Context) error {
	pageSize := uint32(100)
	pageIndex := uint32(0)

	// Get the height we need to sync back to
	stopHeight, err := i.repos.Bridge.GetWrapSyncStopHeight(ctx)
	if err != nil {
		return fmt.Errorf("failed to get wrap sync stop height: %w", err)
	}

	i.logger.Debug("wrap sync starting", zap.Int64("stopHeight", stopHeight))

	for {
		wrapList, err := i.client().BridgeApi.GetAllWrapTokenRequests(pageIndex, pageSize)
		if err != nil {
			return err
		}

		if len(wrapList.List) == 0 {
			break
		}

		// Track if we've reached or passed the stop height
		reachedStopHeight := false

		for _, w := range wrapList.List {
			amount := safeBigIntToInt64(w.Amount, i.logger,
				"wrap amount overflow",
				zap.String("id", w.Id.String()))
			fee := safeBigIntToInt64(w.Fee, i.logger,
				"wrap fee overflow",
				zap.String("id", w.Id.String()))
			wrapRequest := &models.WrapTokenRequest{
				ID:                      w.Id.String(),
				NetworkClass:            int(w.NetworkClass),
				ChainID:                 int(w.ChainId),
				ToAddress:               w.ToAddress,
				TokenStandard:           w.TokenStandard.String(),
				TokenAddress:            w.TokenAddress,
				Amount:                  amount,
				Fee:                     fee,
				Signature:               w.Signature,
				CreationMomentumHeight:  int64(w.CreationMomentumHeight),
				ConfirmationsToFinality: int(w.ConfirmationsToFinality),
			}
			if err := i.repos.Bridge.UpsertWrapRequest(ctx, wrapRequest); err != nil {
				i.logger.Warn("failed to upsert wrap request", zap.String("id", w.Id.String()), zap.Error(err))
			}

			// Check if we've reached the stop height
			if stopHeight > 0 && int64(w.CreationMomentumHeight) <= stopHeight {
				reachedStopHeight = true
			}
		}

		// Stop if we've reached the stop height
		if reachedStopHeight {
			i.logger.Debug("wrap sync reached stop height",
				zap.Uint32("pageIndex", pageIndex),
				zap.Int64("stopHeight", stopHeight))
			break
		}

		// Check if we've fetched all pages
		if len(wrapList.List) < int(pageSize) {
			break
		}
		pageIndex++
	}

	i.logger.Info("bridge sync: wrap requests done", zap.Uint32("pagesProcessed", pageIndex+1), zap.Int64("stopHeight", stopHeight))
	return nil
}

// updateBridgeUnwrapRequests fetches and stores unwrap token requests from the bridge
// Stops early only when an entire page consists of records that exist AND are finalized in our DB
func (i *Indexer) updateBridgeUnwrapRequests(ctx context.Context) error {
	pageSize := uint32(100)
	pageIndex := uint32(0)

	// Get the stop height - oldest unfinalized TX or newest known height
	stopHeight, err := i.repos.Bridge.GetUnwrapSyncStopHeight(ctx)
	if err != nil {
		return fmt.Errorf("failed to get unwrap sync stop height: %w", err)
	}
	i.logger.Debug("unwrap sync starting", zap.Int64("stopHeight", stopHeight))

	for {
		unwrapList, err := i.client().BridgeApi.GetAllUnwrapTokenRequests(pageIndex, pageSize)
		if err != nil {
			return err
		}

		if len(unwrapList.List) == 0 {
			break
		}

		reachedStopHeight := false

		for _, u := range unwrapList.List {
			amount := safeBigIntToInt64(u.Amount, i.logger,
				"unwrap amount overflow",
				zap.String("txHash", u.TransactionHash.String()),
				zap.Int64("logIndex", int64(u.LogIndex)))
			unwrapRequest := &models.UnwrapTokenRequest{
				TransactionHash:            u.TransactionHash.String(),
				LogIndex:                   int64(u.LogIndex),
				NetworkClass:               int(u.NetworkClass),
				ChainID:                    int(u.ChainId),
				ToAddress:                  u.ToAddress.String(),
				TokenStandard:              u.TokenStandard.String(),
				TokenAddress:               u.TokenAddress,
				Amount:                     amount,
				Signature:                  u.Signature,
				RegistrationMomentumHeight: int64(u.RegistrationMomentumHeight),
				Redeemed:                   u.Redeemed > 0,
				Revoked:                    u.Revoked > 0,
				RedeemableIn:               int64(u.RedeemableIn),
			}
			if err := i.repos.Bridge.UpsertUnwrapRequest(ctx, unwrapRequest); err != nil {
				i.logger.Warn("failed to upsert unwrap request",
					zap.String("txHash", u.TransactionHash.String()),
					zap.Int64("logIndex", int64(u.LogIndex)),
					zap.Error(err))
			}

			// Check if we've reached the stop height
			// API returns newest-first, so we stop when we reach or pass the stop height
			if stopHeight > 0 && int64(u.RegistrationMomentumHeight) <= stopHeight {
				reachedStopHeight = true
			}
		}

		// Stop if we've reached the stop height
		if reachedStopHeight {
			break
		}

		// Check if we've fetched all pages
		if len(unwrapList.List) < int(pageSize) {
			break
		}
		pageIndex++
	}

	i.logger.Info("bridge sync: unwrap requests done", zap.Uint32("pagesProcessed", pageIndex+1), zap.Int64("stopHeight", stopHeight))
	return nil
}

// getPillarOwnerAddress returns the owner address for a pillar name
func (i *Indexer) getPillarOwnerAddress(name string) string {
	i.pillarMu.RLock()
	defer i.pillarMu.RUnlock()
	return i.pillarNameToOwner[name]
}

// resolvePillarOwner returns the owner of the pillar that carried name at the
// given height. Indexed registrations are consulted first because the cache only
// knows the current pillar set: a pillar registered since the last refresh, or
// revoked before the historical momentum being indexed, is missing from it.
func (i *Indexer) resolvePillarOwner(ctx context.Context, name string, height uint64) string {
	owner, err := i.repos.PillarUpdate.GetOwnerByNameAtHeight(ctx, name, int64(height))
	if err != nil {
		i.logger.Warn("pillar owner lookup failed, using cached pillars",
			zap.String("name", name), zap.Error(err))
	}
	if owner != "" {
		return owner
	}
	return i.getPillarOwnerAddress(name)
}

// getVotingID computes the voting ID for a project or phase by encoding/decoding
// a VoteByName call. This mimics how the protocol computes the voting ID.
func (i *Indexer) getVotingID(id string) string {
	hash, err := types.HexToHash(id)
	if err != nil {
		i.logger.Warn("getVotingID: invalid hash", zap.String("id", id), zap.Error(err))
		return id
	}

	// Encode VoteByName(id, "", 0) using the Accelerator ABI
	encoded, err := embedded.Accelerator.EncodeFunction("VoteByName", []interface{}{hash, "", uint8(0)})
	if err != nil {
		i.logger.Warn("getVotingID: encode failed", zap.String("id", id), zap.Error(err))
		return id
	}

	// Decode to get the voting ID (first parameter)
	decoded, err := embedded.Accelerator.DecodeFunction(encoded)
	if err != nil {
		i.logger.Warn("getVotingID: decode failed", zap.String("id", id), zap.Error(err))
		return id
	}

	if len(decoded) > 0 {
		if h, ok := decoded[0].(types.Hash); ok {
			return h.String()
		}
	}

	return id
}

// getFusionCancelID computes the cancel ID for a fusion by encoding/decoding
// a CancelFuse call. This mimics how the protocol computes the cancel ID.
func (i *Indexer) getFusionCancelID(id string) string {
	hash, err := types.HexToHash(id)
	if err != nil {
		i.logger.Warn("getFusionCancelID: invalid hash", zap.String("id", id), zap.Error(err))
		return id
	}

	// Encode CancelFuse(id) using the Plasma ABI
	encoded, err := embedded.Plasma.EncodeFunction("CancelFuse", []interface{}{hash})
	if err != nil {
		i.logger.Warn("getFusionCancelID: encode failed", zap.String("id", id), zap.Error(err))
		return id
	}

	// Decode to get the cancel ID (first parameter)
	decoded, err := embedded.Plasma.DecodeFunction(encoded)
	if err != nil {
		i.logger.Warn("getFusionCancelID: decode failed", zap.String("id", id), zap.Error(err))
		return id
	}

	if len(decoded) > 0 {
		if h, ok := decoded[0].(types.Hash); ok {
			return h.String()
		}
	}

	return id
}

// getStakeCancelID computes the cancel ID for a stake by encoding/decoding
// a Cancel call. This mimics how the protocol computes the cancel ID.
func (i *Indexer) getStakeCancelID(id string) string {
	hash, err := types.HexToHash(id)
	if err != nil {
		i.logger.Warn("getStakeCancelID: invalid hash", zap.String("id", id), zap.Error(err))
		return id
	}

	// Encode Cancel(id) using the Stake ABI
	encoded, err := embedded.Stake.EncodeFunction("Cancel", []interface{}{hash})
	if err != nil {
		i.logger.Warn("getStakeCancelID: encode failed", zap.String("id", id), zap.Error(err))
		return id
	}

	// Decode to get the cancel ID (first parameter)
	decoded, err := embedded.Stake.DecodeFunction(encoded)
	if err != nil {
		i.logger.Warn("getStakeCancelID: decode failed", zap.String("id", id), zap.Error(err))
		return id
	}

	if len(decoded) > 0 {
		if h, ok := decoded[0].(types.Hash); ok {
			return h.String()
		}
	}

	return id
}

// GetRepositories returns the repository instances
func (i *Indexer) GetRepositories() *repository.Repositories {
	return i.repos
}

// GetPillars returns the cached pillars
func (i *Indexer) GetPillars() []*models.Pillar {
	i.pillarMu.RLock()
	defer i.pillarMu.RUnlock()
	result := make([]*models.Pillar, len(i.pillars))
	copy(result, i.pillars)
	return result
}

// ProcessMomentumPublic is a public wrapper for processMomentum
// Used by the backfill tool to process individual momentums
func (i *Indexer) ProcessMomentumPublic(ctx context.Context, m *api.Momentum) error {
	return i.processMomentum(ctx, m, processOptions{})
}

// UpdateCachedDataPublic is a public wrapper for updateCachedData
// Used by the backfill tool to ensure pillar data is loaded
func (i *Indexer) UpdateCachedDataPublic(ctx context.Context) error {
	return i.updateCachedData(ctx)
}

// Backfill finds and reprocesses any missing or incomplete momentums.
// Missing = height gaps in the momentums table
// Incomplete = momentums where tx_count > actual account blocks stored
//
// If there are any, it first rolls back the most recent momentums (see
// beginRepair). Catch-up in this or another process indexes them again; one
// that is already running waits until the backfill is done.
func (i *Indexer) Backfill(ctx context.Context) error {
	i.logger.Info("starting backfill check")

	missingHeights, err := i.repos.Momentum.IncompleteHeights(ctx)
	if err != nil {
		return fmt.Errorf("failed to query missing momentums: %w", err)
	}
	if len(missingHeights) == 0 {
		i.logger.Info("backfill: no missing or incomplete momentums found")
		return nil
	}

	i.logger.Info("backfill: found gaps to fill", zap.Int("count", len(missingHeights)))

	tip, release, err := i.beginRepair(ctx)
	if err != nil {
		return fmt.Errorf("prepare backfill: %w", err)
	}
	defer release()
	for len(missingHeights) > 0 && missingHeights[len(missingHeights)-1] > tip {
		missingHeights = missingHeights[:len(missingHeights)-1]
	}
	failed := 0

	// Process each missing momentum
	for idx, height := range missingHeights {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		i.logger.Info("backfill: processing momentum",
			zap.Uint64("height", height),
			zap.Int("progress", idx+1),
			zap.Int("total", len(missingHeights)))

		// Fetch momentum from node
		momentums, err := i.client().LedgerApi.GetMomentumsByHeight(height, 1)
		if err != nil {
			failed++
			i.logger.Error("backfill: failed to fetch momentum",
				zap.Uint64("height", height),
				zap.Error(err))
			continue
		}

		if momentums == nil || len(momentums.List) == 0 {
			failed++
			i.logger.Warn("backfill: momentum not found on node",
				zap.Uint64("height", height))
			continue
		}

		if err := i.backfillMomentum(ctx, momentums.List[0]); err != nil {
			failed++
			i.logger.Error("backfill: failed to process momentum",
				zap.Uint64("height", height),
				zap.Error(err))
		}
	}

	i.logger.Info("backfill: complete",
		zap.Int("processed", len(missingHeights)-failed),
		zap.Int("failed", failed))
	if failed > 0 {
		return fmt.Errorf("backfill: %d of %d momentums could not be repaired", failed, len(missingHeights))
	}
	return nil
}

// backfillMomentum indexes a missing momentum, or only the missing blocks of an
// incomplete one, so running it again never double-counts.
func (i *Indexer) backfillMomentum(ctx context.Context, m *api.Momentum) error {
	stored, err := i.repos.Momentum.GetByHeight(ctx, m.Height)
	if errors.Is(err, pgx.ErrNoRows) {
		return i.processMomentum(ctx, m, processOptions{})
	}
	if err != nil {
		return fmt.Errorf("load stored momentum: %w", err)
	}
	if stored.Hash != m.Hash.String() {
		return fmt.Errorf("stored momentum %s was orphaned by %s; reindex to repair", stored.Hash, m.Hash)
	}

	indexed, err := i.repos.AccountBlock.HashesInMomentum(ctx, int64(m.Height))
	if err != nil {
		return fmt.Errorf("load stored blocks: %w", err)
	}
	return i.processMomentum(ctx, m, processOptions{indexedBlocks: indexed})
}
