//go:build integration

package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkembedded "github.com/0x3639/znn-sdk-go/api/embedded"
	"github.com/0x3639/znn-sdk-go/embedded"
	"github.com/0x3639/znn-sdk-go/rpc_client"
	"github.com/0x3639/znn-sdk-go/utils"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zenon-network/go-zenon/chain/nom"
	"github.com/zenon-network/go-zenon/common/types"
	"github.com/zenon-network/go-zenon/rpc/api"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

// journaledTables are the tables the per-momentum transaction writes. All of
// them must carry the undo trigger from migration 019.
var journaledTables = []string{
	"momentums", "account_blocks", "accounts", "balances", "tokens",
	"pillars", "pillar_updates", "sentinels", "stakes", "fusions", "votes",
	"delegations", "cumulative_rewards", "reward_transactions",
	"token_mints", "token_burns", "swap_retrievals", "htlcs", "ptlcs",
}

var (
	alice = types.ParseAddressPanic("z1qzal6c5s9rjnnxd2z7dvdhjxpmmj4fmw56a0mz")
	bob   = types.ParseAddressPanic("z1qr4pexnnfaexqqz8nscjjcsajy5hdqfkgadvwx")
	carol = types.ParseAddressPanic("z1qzzpkamentranx3fktyt0pr6kfd00rjpye5y0n")
)

// scriptedChain is a JSON-RPC node serving a hand-built chain.
type scriptedChain struct {
	mu        sync.Mutex
	momentums []*api.Momentum
	blocks    map[types.Hash]*api.AccountBlock
	tokens    map[types.ZenonTokenStandard]*sdkembedded.Token
	seq       int
}

func newScriptedChain() *scriptedChain {
	return &scriptedChain{
		blocks: map[types.Hash]*api.AccountBlock{},
		tokens: map[types.ZenonTokenStandard]*sdkembedded.Token{
			types.QsrTokenStandard: {
				Name: "QSR", Symbol: "QSR", Owner: types.TokenContract, TokenStandard: types.QsrTokenStandard,
				TotalSupply: big.NewInt(1000), MaxSupply: big.NewInt(2000),
			},
		},
	}
}

func (c *scriptedChain) nextHash(kind string) types.Hash {
	c.seq++
	return types.NewHash([]byte(fmt.Sprintf("%s-%d", kind, c.seq)))
}

// fork returns a chain sharing the first height momentums.
func (c *scriptedChain) fork(height, seqOffset int) *scriptedChain {
	f := newScriptedChain()
	f.momentums = append(f.momentums, c.momentums[:height]...)
	for h, b := range c.blocks {
		f.blocks[h] = b
	}
	f.seq = c.seq + seqOffset
	return f
}

// momentum appends a momentum confirming the given blocks.
func (c *scriptedChain) momentum(blocks ...*api.AccountBlock) {
	height := uint64(len(c.momentums) + 1)
	m := &nom.Momentum{Hash: c.nextHash("momentum"), Height: height, TimestampUnix: 1700000000 + 10*height}
	if height > 1 {
		m.PreviousHash = c.momentums[height-2].Hash
	}
	for _, b := range blocks {
		b.MomentumAcknowledged = types.HashHeight{Hash: m.PreviousHash, Height: height - 1}
		c.blocks[b.Hash] = b
		m.Content = append(m.Content, &types.AccountHeader{
			Address: b.Address, HashHeight: types.HashHeight{Hash: b.Hash, Height: b.Height},
		})
	}
	// Nodes list blocks by address, then height.
	sort.Slice(m.Content, nom.AccountBlockHeaderComparer(m.Content))
	c.momentums = append(c.momentums, &api.Momentum{Momentum: m, Producer: bob})
}

func (c *scriptedChain) send(blockType uint64, from, to types.Address, zts types.ZenonTokenStandard, amount int64, data []byte) *api.AccountBlock {
	return &api.AccountBlock{AccountBlock: nom.AccountBlock{
		BlockType: blockType, Hash: c.nextHash("block"), Height: uint64(c.seq),
		Address: from, ToAddress: to, Amount: big.NewInt(amount), TokenStandard: zts, Data: data,
	}}
}

func (c *scriptedChain) userSend(from, to types.Address, zts types.ZenonTokenStandard, amount int64, data []byte) *api.AccountBlock {
	return c.send(utils.BlockTypeUserSend, from, to, zts, amount, data)
}

func (c *scriptedChain) userReceive(send *api.AccountBlock) *api.AccountBlock {
	b := c.send(utils.BlockTypeUserReceive, send.ToAddress, types.ZeroAddress, types.ZeroTokenStandard, 0, nil)
	b.PairedAccountBlock = send
	return b
}

const (
	callOK     = 1
	callFailed = 2
)

// contractReceive answers a contract call with the given status and emits the
// descendant sends.
func (c *scriptedChain) contractReceive(call *api.AccountBlock, status byte, descendants ...*api.AccountBlock) *api.AccountBlock {
	b := c.send(utils.BlockTypeContractReceive, call.ToAddress, types.ZeroAddress, types.ZeroTokenStandard, 0,
		[]byte{0, 0, 0, 0, 0, 0, 0, status})
	b.PairedAccountBlock = call
	for _, d := range descendants {
		b.DescendantBlocks = append(b.DescendantBlocks, &d.AccountBlock)
	}
	return b
}

func (c *scriptedChain) serve(method string, params []json.RawMessage) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch method {
	case "ledger.getFrontierMomentum":
		if len(c.momentums) == 0 {
			return nil
		}
		return c.momentums[len(c.momentums)-1]
	case "ledger.getMomentumsByHeight":
		var from, count int
		_ = json.Unmarshal(params[0], &from)
		_ = json.Unmarshal(params[1], &count)
		list := []*api.Momentum{}
		for h := from; h < from+count && h <= len(c.momentums); h++ {
			list = append(list, c.momentums[h-1])
		}
		return map[string]any{"count": len(list), "list": list}
	case "ledger.getAccountBlockByHash":
		var hash types.Hash
		_ = json.Unmarshal(params[0], &hash)
		b, ok := c.blocks[hash]
		if !ok {
			return nil
		}
		if b.IsSendBlock() { // nodes report the receiver, if there is one already
			for _, r := range c.blocks {
				if r.PairedAccountBlock != nil && r.PairedAccountBlock.Hash == hash {
					send, receiver := *b, *r
					receiver.PairedAccountBlock = nil
					send.PairedAccountBlock = &receiver
					return &send
				}
			}
		}
		return b
	case "embedded.token.getByZts":
		var zts string
		_ = json.Unmarshal(params[0], &zts)
		token, ok := c.tokens[types.ParseZTSPanic(zts)]
		if !ok {
			return nil
		}
		return map[string]any{ // nodes send amounts as strings
			"name": token.Name, "symbol": token.Symbol, "domain": token.Domain, "decimals": token.Decimals,
			"owner": token.Owner, "tokenStandard": token.TokenStandard,
			"totalSupply": token.TotalSupply.String(), "maxSupply": token.MaxSupply.String(),
			"isBurnable": token.IsBurnable, "isMintable": token.IsMintable, "isUtility": token.IsUtility,
		}
	case "ledger.getAccountInfoByAddress":
		// Balance = number of blocks this branch holds for the address, so a
		// balance written by an orphaned momentum is distinguishable.
		var address types.Address
		_ = json.Unmarshal(params[0], &address)
		var n int64
		for _, m := range c.momentums {
			for _, h := range m.Content {
				if h.Address == address {
					n++
				}
			}
		}
		return &api.AccountInfo{Address: address, BalanceInfoMap: map[types.ZenonTokenStandard]*api.BalanceInfo{
			types.ZnnTokenStandard: {
				TokenInfo: &api.Token{TotalSupply: big.NewInt(1), MaxSupply: big.NewInt(1), ZenonTokenStandard: types.ZnnTokenStandard},
				Balance:   big.NewInt(n),
			},
		}}
	}
	return nil
}

// switchableNode serves whichever chain is currently set, so a test can
// reorganize the node under a running indexer.
type switchableNode struct {
	mu    sync.Mutex
	chain *scriptedChain
	// onCall, if set, runs before each request is answered, and may call set.
	onCall func(method string)
}

func (n *switchableNode) set(c *scriptedChain) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.chain = c
}

func newSyncIndexer(t *testing.T, chain *scriptedChain) (*Indexer, *switchableNode) {
	t.Helper()
	pool := newTestPool(t)
	node := &switchableNode{chain: chain}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		node.mu.Lock()
		onCall := node.onCall
		node.mu.Unlock()
		if onCall != nil {
			onCall(req.Method)
		}
		node.mu.Lock()
		current := node.chain
		node.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID, "result": current.serve(req.Method, req.Params),
		})
	}))
	t.Cleanup(srv.Close)
	client, err := rpc_client.NewRpcClient(srv.URL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(client.Stop)
	return NewIndexer(client, pool, zap.NewNop()), node
}

func mustCatchUp(t *testing.T, i *Indexer, want uint64) {
	t.Helper()
	got, err := i.catchUp(context.Background())
	if err != nil {
		t.Fatalf("catchUp: %v", err)
	}
	if got != want {
		t.Fatalf("catchUp reached %d, want %d", got, want)
	}
}

// dumpTables returns the content of every journaled table, without the serial
// ids, which legitimately differ between two ways of reaching the same state.
func dumpTables(t *testing.T) map[string][]string {
	t.Helper()
	serial := map[string]bool{
		"pillar_updates": true, "votes": true, "delegations": true,
		"cumulative_rewards": true, "token_mints": true, "token_burns": true,
	}
	out := map[string][]string{}
	for _, table := range journaledTables {
		row := "to_jsonb(t)"
		if serial[table] {
			row += " - 'id'"
		}
		rows, err := testPool.Query(context.Background(),
			fmt.Sprintf(`SELECT (%s)::text AS r FROM %s t ORDER BY r`, row, table))
		if err != nil {
			t.Fatalf("dump %s: %v", table, err)
		}
		for rows.Next() {
			var r string
			if err := rows.Scan(&r); err != nil {
				t.Fatalf("dump %s: %v", table, err)
			}
			out[table] = append(out[table], r)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("dump %s: %v", table, err)
		}
	}
	return out
}

func queryInt(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := testPool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func encode(t *testing.T, contract string, method string, args ...any) []byte {
	t.Helper()
	abis := map[string]interface {
		EncodeFunction(string, []interface{}) ([]byte, error)
	}{
		"stake": embedded.Stake, "token": embedded.Token, "plasma": embedded.Plasma,
		"pillar": embedded.Pillar, "common": embedded.Common, "ptlc": ptlcABI,
		"sentinel": embedded.Sentinel, "accelerator": embedded.Accelerator,
	}
	data, err := abis[contract].EncodeFunction(method, args)
	if err != nil {
		t.Fatalf("encode %s.%s: %v", contract, method, err)
	}
	return data
}

// addBranchActivity appends momentums touching inserts, updates and counters in
// as many tables as possible. Different amounts make branches distinguishable.
func addBranchActivity(t *testing.T, c *scriptedChain, amount int64) {
	t.Helper()
	pillar, token, stake, plasma := types.PillarContract, types.TokenContract, types.StakeContract, types.PlasmaContract

	transfer := c.userSend(alice, bob, types.ZnnTokenStandard, amount, nil)
	stakeCall := c.userSend(alice, stake, types.ZnnTokenStandard, amount, encode(t, "stake", "Stake", int64(2592000)))
	fuseCall := c.userSend(bob, plasma, types.QsrTokenStandard, amount, encode(t, "plasma", "Fuse", alice))
	delegate := c.userSend(alice, pillar, types.ZnnTokenStandard, 0, encode(t, "pillar", "Delegate", "base-pillar"))
	burn := c.userSend(bob, token, types.QsrTokenStandard, amount, encode(t, "token", "Burn"))
	c.momentum(transfer, stakeCall, fuseCall, delegate, burn)

	c.momentum(
		c.userReceive(transfer),
		c.contractReceive(stakeCall, callOK),
		c.contractReceive(fuseCall, callOK),
		c.contractReceive(delegate, callOK),
		c.contractReceive(burn, callOK),
	)
}

func baseChain(t *testing.T) *scriptedChain {
	t.Helper()
	c := newScriptedChain()
	c.momentum()
	register := c.userSend(bob, types.PillarContract, types.ZnnTokenStandard, 15000,
		encode(t, "pillar", "Register", "base-pillar", bob, bob, uint8(10), uint8(90)))
	c.momentum(register)
	c.momentum(c.contractReceive(register, callOK))
	return c
}

// The database after a reorg must be identical to one that only ever saw the
// winning branch: rows, running totals and balances alike.
func TestIntegration_Reorg_MatchesFreshIndexOfWinningBranch(t *testing.T) {
	base := baseChain(t)
	addBranchActivity(t, base, 100)
	forkHeight := len(base.momentums)

	loser := base.fork(forkHeight, 1000)
	addBranchActivity(t, loser, 7)
	winner := base.fork(forkHeight, 2000)
	addBranchActivity(t, winner, 9)
	addBranchActivity(t, winner, 11)

	idx, _ := newSyncIndexer(t, winner)
	mustCatchUp(t, idx, uint64(len(winner.momentums)))
	want := dumpTables(t)

	idx, node := newSyncIndexer(t, base)
	mustCatchUp(t, idx, uint64(forkHeight))
	atFork := dumpTables(t)
	node.set(loser)
	mustCatchUp(t, idx, uint64(len(loser.momentums)))
	if reflect.DeepEqual(dumpTables(t), atFork) {
		t.Fatal("losing branch changed nothing; the test proves nothing")
	}

	node.set(winner)
	mustCatchUp(t, idx, uint64(len(winner.momentums)))
	diffTables(t, dumpTables(t), want)
}

// A branch of the same length replaces the tip without extending it. The next
// momentum would reveal that, but the stored tip should not be wrong until then.
func TestIntegration_Reorg_ToABranchOfTheSameHeight(t *testing.T) {
	base := baseChain(t)
	addBranchActivity(t, base, 100)
	loser, winner := base.fork(5, 1000), base.fork(5, 2000)
	addBranchActivity(t, loser, 7)
	addBranchActivity(t, winner, 9)

	idx, _ := newSyncIndexer(t, winner)
	mustCatchUp(t, idx, 7)
	want := dumpTables(t)

	idx, node := newSyncIndexer(t, loser)
	mustCatchUp(t, idx, 7)
	node.set(winner)
	mustCatchUp(t, idx, 7)
	diffTables(t, dumpTables(t), want)

	// A node that is merely behind proves nothing about the stored tip.
	node.set(base)
	mustCatchUp(t, idx, 7)
	diffTables(t, dumpTables(t), want)
}

// One URL can lead to several nodes, or to a proxy with a stale answer. Neither
// may undo valid momentums or keep catch-up busy without a pause.
func TestIntegration_CatchUp_StopsWhenNodeAnswersDisagree(t *testing.T) {
	base := baseChain(t)
	addBranchActivity(t, base, 100)
	ours, other := base.fork(5, 1000), base.fork(5, 2000)
	addBranchActivity(t, ours, 7)
	addBranchActivity(t, other, 9)
	longer := other.fork(7, 3000)
	longer.momentum()

	for name, tc := range map[string]struct{ frontier, momentums *scriptedChain }{
		"other branch of the same height, momentums from ours": {other, ours},
		"other branch of the same height, momentums behind":    {other, base},
		"longer branch, momentums behind":                      {longer, base},
	} {
		t.Run(name, func(t *testing.T) {
			idx, node := newSyncIndexer(t, ours)
			mustCatchUp(t, idx, 7)
			before := dumpTables(t)
			var calls atomic.Int32
			node.onCall = func(method string) {
				n := calls.Add(1)
				node.set(tc.momentums)
				// The longer branch is noticed by a momentum that does not build on the tip.
				if method == "ledger.getFrontierMomentum" || (tc.frontier == longer && n == 2) {
					node.set(tc.frontier)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if got, err := idx.catchUp(ctx); err != nil || got != 7 {
				t.Fatalf("catchUp = %d, %v after %d calls; want 7", got, err, calls.Load())
			}
			if n := calls.Load(); n > 3 {
				t.Errorf("%d calls, want at most 3", n)
			}
			diffTables(t, dumpTables(t), before)
		})
	}

	t.Run("nodes taking turns", func(t *testing.T) {
		idx, node := newSyncIndexer(t, ours)
		mustCatchUp(t, idx, 7)
		var frontiers atomic.Int32
		node.onCall = func(method string) {
			if method == "ledger.getFrontierMomentum" {
				// Two answers from one node, then two from the other.
				node.set([]*scriptedChain{other, other, ours, ours}[(frontiers.Add(1)-1)%4])
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if got, err := idx.catchUp(ctx); err != nil || got != 7 {
			t.Fatalf("catchUp = %d, %v after %d frontiers; want 7", got, err, frontiers.Load())
		}
		if n := frontiers.Load(); n > 3 {
			t.Errorf("asked for the frontier %d times, want at most 3", n)
		}

		// Once the nodes agree, the next pass ends up on their branch.
		node.onCall = nil
		node.set(longer)
		mustCatchUp(t, idx, 8)
		if n := queryInt(t, `SELECT COUNT(*) FROM momentums WHERE height = 8 AND hash = $1`, longer.momentums[7].Hash.String()); n != 1 {
			t.Error("tip is not on the agreed branch")
		}
	})
}

// A node without any momentum yet is behind, not on another branch.
func TestIntegration_CatchUp_EmptyNode(t *testing.T) {
	zeroHeight := newScriptedChain()
	zeroHeight.momentums = append(zeroHeight.momentums, &api.Momentum{Momentum: &nom.Momentum{}})
	for name, empty := range map[string]*scriptedChain{"null": newScriptedChain(), "height 0": zeroHeight} {
		t.Run(name, func(t *testing.T) {
			idx, node := newSyncIndexer(t, empty)
			onlyFrontier := func(method string) {
				if method != "ledger.getFrontierMomentum" {
					t.Errorf("unexpected call of %s", method)
				}
			}
			node.onCall = onlyFrontier
			mustCatchUp(t, idx, 0)

			node.onCall = nil
			node.set(baseChain(t))
			mustCatchUp(t, idx, 3)
			node.onCall = onlyFrontier
			node.set(empty)
			mustCatchUp(t, idx, 3)
		})
	}
}

// A node on an unrelated chain must not cause a rollback.
func TestIntegration_Reorg_RefusesUnrelatedChain(t *testing.T) {
	ours := baseChain(t)
	idx, node := newSyncIndexer(t, ours)
	mustCatchUp(t, idx, 3)
	before := dumpTables(t)

	other := newScriptedChain()
	other.seq = 5000
	for n := 0; n < 5; n++ {
		other.momentum()
	}
	node.set(other)
	if _, err := idx.catchUp(context.Background()); err == nil || !strings.Contains(err.Error(), "different network or fork") {
		t.Fatalf("catchUp error = %v, want refusal", err)
	}
	if !reflect.DeepEqual(dumpTables(t), before) {
		t.Error("database changed")
	}
}

// Without journal coverage a rollback must fail as a whole.
func TestIntegration_Reorg_FailsWithoutUndoCoverage(t *testing.T) {
	base := baseChain(t)
	loser, winner := base.fork(3, 1000), base.fork(3, 2000)
	addBranchActivity(t, loser, 7)
	addBranchActivity(t, winner, 9)
	winner.momentum()

	idx, node := newSyncIndexer(t, loser)
	mustCatchUp(t, idx, 5)
	if _, err := testPool.Exec(context.Background(), `DELETE FROM momentum_undo WHERE height = 4`); err != nil {
		t.Fatal(err)
	}
	before := dumpTables(t)
	node.set(winner)
	if _, err := idx.catchUp(context.Background()); err == nil || !strings.Contains(err.Error(), "undo log covers 1 of the 2") {
		t.Fatalf("catchUp error = %v, want coverage failure", err)
	}
	if !reflect.DeepEqual(dumpTables(t), before) {
		t.Error("database changed")
	}
}

func TestIntegration_UndoTriggerOnEveryJournaledTable(t *testing.T) {
	newTestPool(t)
	for _, table := range journaledTables {
		if n := queryInt(t, `SELECT COUNT(*) FROM pg_trigger WHERE tgname = 'momentum_undo_trg' AND tgrelid = $1::regclass`, table); n != 1 {
			t.Errorf("%s has no undo trigger", table)
		}
	}
}

// A block the node cannot serve must fail the momentum, not be skipped.
func TestIntegration_MissingBlockFailsMomentum(t *testing.T) {
	c := newScriptedChain()
	c.momentum()
	good := c.userSend(alice, bob, types.ZnnTokenStandard, 5, nil)
	lost := c.userSend(bob, alice, types.ZnnTokenStandard, 5, nil)
	c.momentum(good, lost)
	delete(c.blocks, lost.Hash)

	idx, _ := newSyncIndexer(t, c)
	if err := idx.processMomentum(context.Background(), c.momentums[1], processOptions{}); err == nil {
		t.Fatal("processMomentum succeeded with a missing block")
	}
	if n := queryInt(t, `SELECT (SELECT COUNT(*) FROM momentums) + (SELECT COUNT(*) FROM account_blocks)`); n != 0 {
		t.Errorf("%d rows written for a failed momentum", n)
	}
}

func TestIntegration_RejectedCallsAreNotEvents(t *testing.T) {
	c := newScriptedChain()
	c.momentum()
	ok := c.userSend(alice, types.StakeContract, types.ZnnTokenStandard, 5, encode(t, "stake", "Stake", int64(2592000)))
	rejected := c.userSend(alice, types.StakeContract, types.ZnnTokenStandard, 6, encode(t, "stake", "Stake", int64(2592000)))
	c.momentum(ok, rejected)
	c.momentum(c.contractReceive(ok, callOK), c.contractReceive(rejected, callFailed))
	earlyCancel := c.userSend(alice, types.StakeContract, types.ZnnTokenStandard, 0, encode(t, "stake", "Cancel", ok.Hash))
	c.momentum(earlyCancel)
	c.momentum(c.contractReceive(earlyCancel, callFailed))

	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, 5)
	if n := queryInt(t, `SELECT COUNT(*) FROM stakes`); n != 1 {
		t.Errorf("stakes = %d, want only the accepted one", n)
	}
	if n := queryInt(t, `SELECT COUNT(*) FROM stakes WHERE id = $1 AND is_active`, ok.Hash.String()); n != 1 {
		t.Error("rejected Cancel deactivated the stake")
	}
}

// Contract state derived from calls must match what the contract itself stores.
func TestIntegration_ContractStateMatchesNode(t *testing.T) {
	custom := types.ParseZTSPanic("zts159y2vegj5zey5d3ka3tsgd")
	c := newScriptedChain()
	c.tokens[custom] = &sdkembedded.Token{
		Name: "Custom", Symbol: "CST", Owner: bob, TokenStandard: custom,
		TotalSupply: big.NewInt(90), MaxSupply: big.NewInt(90), IsBurnable: true,
	}
	c.momentum()

	issued := c.userSend(alice, bob, custom, 1, nil)
	issued.TokenInfo = &api.Token{
		TokenName: "Custom", TokenSymbol: "CST", Owner: alice, ZenonTokenStandard: custom,
		TotalSupply: big.NewInt(100), MaxSupply: big.NewInt(1000), IsBurnable: true, IsMintable: true,
	}
	c.momentum(issued)

	calls := []*api.AccountBlock{
		c.userSend(alice, types.TokenContract, types.ZnnTokenStandard, 0, encode(t, "token", "UpdateToken", custom, bob, false, true)),
		c.userSend(alice, types.StakeContract, types.ZnnTokenStandard, 5, encode(t, "stake", "Stake", int64(2592000))),
		c.userSend(alice, types.PlasmaContract, types.QsrTokenStandard, 6, encode(t, "plasma", "Fuse", bob)),
		c.userSend(alice, types.SentinelContract, types.ZnnTokenStandard, 7, encode(t, "sentinel", "Register")),
	}
	register := c.userSend(bob, types.PillarContract, types.ZnnTokenStandard, 15000,
		encode(t, "pillar", "Register", "new-pillar", bob, alice, uint8(10), uint8(90)))
	c.momentum(append(calls, register)...)

	slotBurn := c.send(utils.BlockTypeContractSend, types.PillarContract, types.TokenContract, types.QsrTokenStandard, 160000,
		encode(t, "token", "Burn"))
	receives := []*api.AccountBlock{c.contractReceive(register, callOK, slotBurn), slotBurn}
	for _, call := range calls {
		receives = append(receives, c.contractReceive(call, callOK))
	}
	c.momentum(receives...)

	revoke := c.userSend(alice, types.SentinelContract, types.ZnnTokenStandard, 0, encode(t, "sentinel", "Revoke"))
	revokePillar := c.userSend(bob, types.PillarContract, types.ZnnTokenStandard, 0, encode(t, "pillar", "Revoke", "new-pillar"))
	c.momentum(revoke, revokePillar)
	c.momentum(c.contractReceive(revoke, callOK), c.contractReceive(revokePillar, callOK))

	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, 6)

	acknowledged := int64(c.momentums[2].TimestampUnix)
	for name, query := range map[string]struct {
		sql  string
		args []any
	}{
		"token": {`SELECT COUNT(*) FROM tokens WHERE token_standard = $1 AND owner = $2
			AND NOT is_mintable AND is_burnable AND total_supply = 90 AND max_supply = 90`, []any{custom.String(), bob.String()}},
		"stake": {`SELECT COUNT(*) FROM stakes WHERE start_timestamp = $1 AND expiration_timestamp = $2`,
			[]any{acknowledged, acknowledged + 2592000}},
		"fusion":   {`SELECT COUNT(*) FROM fusions WHERE momentum_height = 4 AND expiration_height = 3603`, nil},
		"sentinel": {`SELECT COUNT(*) FROM sentinels WHERE owner = $1 AND registration_timestamp = $2 AND NOT active`, []any{alice.String(), acknowledged}},
		"pillar": {`SELECT COUNT(*) FROM pillars WHERE name = 'new-pillar' AND owner_address = $1 AND withdraw_address = $2
			AND slot_cost_qsr = 160000 AND spawn_timestamp = $3 AND is_revoked AND revoke_timestamp = $4`,
			[]any{bob.String(), alice.String(), acknowledged, int64(c.momentums[4].TimestampUnix)}},
	} {
		if n := queryInt(t, query.sql, query.args...); n != 1 {
			t.Errorf("%s row does not match the contract's state", name)
		}
	}
}

// A pillar has one vote per proposal, whichever way it casts it.
func TestIntegration_VotesBelongToThePillarOwner(t *testing.T) {
	producer := carol
	proposal := types.NewHash([]byte("proposal"))
	c := newScriptedChain()
	c.momentum()
	register := c.userSend(bob, types.PillarContract, types.ZnnTokenStandard, 15000,
		encode(t, "pillar", "Register", "voter", producer, bob, uint8(10), uint8(90)))
	c.momentum(register)
	c.momentum(c.contractReceive(register, callOK))
	byName := c.userSend(bob, types.AcceleratorContract, types.ZnnTokenStandard, 0, encode(t, "accelerator", "VoteByName", proposal, "voter", uint8(0)))
	c.momentum(byName)
	c.momentum(c.contractReceive(byName, callOK))
	byProducer := c.userSend(producer, types.AcceleratorContract, types.ZnnTokenStandard, 0, encode(t, "accelerator", "VoteByProdAddress", proposal, uint8(1)))
	c.momentum(byProducer)
	c.momentum(c.contractReceive(byProducer, callOK))

	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, 7)
	if n := queryInt(t, `SELECT COUNT(*) FROM votes`); n != 1 {
		t.Errorf("votes = %d, want 1", n)
	}
	if n := queryInt(t, `SELECT COUNT(*) FROM votes WHERE voter_address = $1 AND vote = 1`, bob.String()); n != 1 {
		t.Error("the later vote, cast by producer address, did not replace the pillar's vote")
	}
}

// addRewardActivity claims a reward and, separately, gets a stake refunded.
func addRewardActivity(t *testing.T, c *scriptedChain, amount int64) {
	t.Helper()
	claim := c.userSend(alice, types.StakeContract, types.ZnnTokenStandard, 0, encode(t, "common", "CollectReward"))
	cancel := c.userSend(alice, types.StakeContract, types.ZnnTokenStandard, 0, encode(t, "stake", "Cancel", types.ZeroHash))
	c.momentum(claim, cancel)

	mint := c.send(utils.BlockTypeContractSend, types.StakeContract, types.TokenContract, types.ZnnTokenStandard, 0,
		encode(t, "token", "Mint", types.QsrTokenStandard, big.NewInt(amount), alice))
	refund := c.send(utils.BlockTypeContractSend, types.StakeContract, alice, types.ZnnTokenStandard, 999, nil)
	c.momentum(c.contractReceive(claim, callOK, mint), mint, c.contractReceive(cancel, callOK, refund), refund)

	payout := c.send(utils.BlockTypeContractSend, types.TokenContract, alice, types.QsrTokenStandard, amount, nil)
	c.momentum(c.contractReceive(mint, callOK, payout), payout)
	c.momentum(c.userReceive(payout), c.userReceive(refund))
}

func TestIntegration_RewardsAreMintedPayoutsNotRefunds(t *testing.T) {
	c := newScriptedChain()
	c.momentum()
	addRewardActivity(t, c, 250)
	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, 5)

	check := func(stage string) {
		t.Helper()
		if n := queryInt(t, `SELECT COUNT(*) FROM reward_transactions`); n != 1 {
			t.Errorf("%s: reward_transactions = %d, want 1", stage, n)
		}
		if n := queryInt(t, `SELECT COALESCE(SUM(amount), 0)::bigint FROM cumulative_rewards
			WHERE address = $1 AND token_standard = $2 AND reward_type = $3`,
			alice.String(), models.QsrTokenStandard, int(models.RewardTypeStake)); n != 250 {
			t.Errorf("%s: cumulative stake reward = %d, want 250", stage, n)
		}
	}
	check("live")
	live := dumpTables(t)

	forgetUndo(t, 5)
	if _, err := idx.repos.Reward.Rebuild(context.Background()); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	check("rebuilt")
	if rebuilt := dumpTables(t); !reflect.DeepEqual(rebuilt["reward_transactions"], live["reward_transactions"]) {
		t.Errorf("rebuild differs from live:\n got %v\nwant %v", rebuilt["reward_transactions"], live["reward_transactions"])
	}

	if n := queryInt(t, `SELECT znn_received FROM accounts WHERE address = $1`, alice.String()); n != 999 {
		t.Errorf("znn_received = %d, want 999 (taken from the paired send)", n)
	}
}

// forgetUndo makes the momentums up to height as old as those outside the undo
// window, or as those an indexer without an undo log wrote.
func forgetUndo(t *testing.T, height int) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), `DELETE FROM momentum_undo WHERE height <= $1`, height); err != nil {
		t.Fatal(err)
	}
}

// indexWithout indexes the chain as an indexer that failed to fetch one block:
// everything about the block is missing, except from the momentum's tx_count.
func indexWithout(t *testing.T, idx *Indexer, node *switchableNode, c *scriptedChain, height int, lost types.Hash) {
	t.Helper()
	full := c.momentums[height-1]
	partial := *full.Momentum
	partial.Content = nil
	for _, h := range full.Content {
		if h.Hash != lost {
			partial.Content = append(partial.Content, h)
		}
	}
	served := c.fork(len(c.momentums), 0)
	served.momentums[height-1] = &api.Momentum{Momentum: &partial, Producer: full.Producer}
	node.set(served)
	mustCatchUp(t, idx, uint64(len(c.momentums)))
	if _, err := testPool.Exec(context.Background(), `UPDATE momentums SET tx_count = $2 WHERE height = $1`, height, len(full.Content)); err != nil {
		t.Fatal(err)
	}
	node.set(c)
}

// diffTables reports the rows only one of the two dumps has.
func diffTables(t *testing.T, got, want map[string][]string) {
	t.Helper()
	only := func(in, notIn []string) string {
		seen := map[string]bool{}
		for _, row := range notIn {
			seen[row] = true
		}
		var out string
		for _, row := range in {
			if !seen[row] {
				out += "\n     " + row
			}
		}
		return out
	}
	for _, table := range journaledTables {
		if !reflect.DeepEqual(got[table], want[table]) {
			t.Errorf("%s:\n got%s\nwant%s", table, only(got[table], want[table]), only(want[table], got[table]))
		}
	}
}

// Whichever block is missing, repairing its momentum must leave the database as
// if it had never been lost.
func TestIntegration_Backfill_RestoresAnyLostBlock(t *testing.T) {
	ctx := context.Background()
	c := baseChain(t)
	addBranchActivity(t, c, 100)
	addRewardActivity(t, c, 250)
	c.momentum(c.userSend(alice, bob, types.ZnnTokenStandard, 1, nil)) // never received
	repairable := len(c.momentums)
	addBranchActivity(t, c, 3) // still in the undo log when the repair runs

	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, uint64(len(c.momentums)))
	want := dumpTables(t)

	// The pillar registration (momentum 3) is left out: later momentums were
	// indexed without the pillar, and only a reindex repairs that.
	for height := 4; height <= repairable; height++ {
		for _, lost := range c.momentums[height-1].Content {
			t.Run(fmt.Sprintf("%d/%s", height, lost.Hash.String()[:8]), func(t *testing.T) {
				idx, node := newSyncIndexer(t, c)
				indexWithout(t, idx, node, c, height, lost.Hash)
				if reflect.DeepEqual(dumpTables(t), want) {
					t.Fatal("nothing is missing; the test proves nothing")
				}
				forgetUndo(t, repairable)
				if err := idx.Backfill(ctx); err != nil {
					t.Fatalf("Backfill: %v", err)
				}
				if _, err := idx.repos.Reward.Rebuild(ctx); err != nil {
					t.Fatalf("Rebuild: %v", err)
				}
				mustCatchUp(t, idx, uint64(len(c.momentums)))
				diffTables(t, dumpTables(t), want)
			})
		}
	}
}

// announcedHeights returns the heights the statements run by f announce to the
// streaming API, per channel.
func announcedHeights(t *testing.T, f func()) map[string][]uint64 {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, testPool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, `LISTEN momentum_new; LISTEN account_block_new; LISTEN test_done`); err != nil {
		t.Fatal(err)
	}
	f()
	// Notifications arrive in commit order, so this one marks the end.
	if _, err := testPool.Exec(ctx, `NOTIFY test_done`); err != nil {
		t.Fatal(err)
	}
	heights := map[string][]uint64{}
	for {
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		n, err := conn.WaitForNotification(waitCtx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if n.Channel == "test_done" {
			return heights
		}
		var event struct {
			Height         uint64 `json:"height"`
			MomentumHeight uint64 `json:"momentum_height"`
		}
		if err := json.Unmarshal([]byte(n.Payload), &event); err != nil {
			t.Fatal(err)
		}
		if n.Channel == "account_block_new" {
			event.Height = event.MomentumHeight
		}
		if seen := heights[n.Channel]; len(seen) == 0 || seen[len(seen)-1] != event.Height {
			heights[n.Channel] = append(seen, event.Height)
		}
	}
}

// To stream clients, a height they already passed means that everything from
// there on was replaced. A filled gap must not look like that.
func TestIntegration_Backfill_DoesNotAnnounceFilledGaps(t *testing.T) {
	ctx := context.Background()
	c := baseChain(t)
	addBranchActivity(t, c, 100)
	addBranchActivity(t, c, 3)

	for name, damage := range map[string]string{
		"missing momentum": `WITH b AS (DELETE FROM account_blocks WHERE momentum_height = 4) DELETE FROM momentums WHERE height = 4`,
		"missing block":    `DELETE FROM account_blocks WHERE hash = (SELECT MIN(hash) FROM account_blocks WHERE momentum_height = 4)`,
	} {
		t.Run(name, func(t *testing.T) {
			idx, _ := newSyncIndexer(t, c)
			mustCatchUp(t, idx, 7)
			forgetUndo(t, 5) // an undo log shorter than its window
			if _, err := testPool.Exec(ctx, damage); err != nil {
				t.Fatal(err)
			}
			got := announcedHeights(t, func() {
				if err := idx.Backfill(ctx); err != nil {
					t.Fatalf("Backfill: %v", err)
				}
			})
			if len(got) != 0 {
				t.Errorf("backfill announced %v, want nothing", got)
			}
			if n := queryInt(t, `SELECT COUNT(*) FROM momentums WHERE height = 4 AND tx_count =
				(SELECT COUNT(*) FROM account_blocks WHERE momentum_height = 4)`); n != 1 {
				t.Error("gap was not filled")
			}

			// What the backfill rolled back is announced when it is indexed again.
			got = announcedHeights(t, func() { mustCatchUp(t, idx, 7) })
			want := map[string][]uint64{"momentum_new": {6, 7}, "account_block_new": {6, 7}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("catch-up announced %v, want %v", got, want)
			}
		})
	}
}

// Entries below a stretch that was indexed without the undo log hold rows from
// before the repair too.
func TestIntegration_RepairLeavesNoUndoEntries(t *testing.T) {
	ctx := context.Background()
	c := baseChain(t)
	addBranchActivity(t, c, 100)
	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, 5)
	if _, err := testPool.Exec(ctx, `DELETE FROM momentum_undo WHERE height = 4`); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `SELECT rollback_journaled_momentums()`); err != nil {
		t.Fatal(err)
	}
	if tip := queryInt(t, `SELECT MAX(height) FROM momentums`); tip != 4 {
		t.Errorf("tip = %d, want 4", tip)
	}
	if n := queryInt(t, `SELECT COUNT(*) FROM momentum_undo`); n != 0 {
		t.Errorf("%d undo entries left", n)
	}
}

func TestIntegration_Backfill_NeedsOnlyOnePoolConnection(t *testing.T) {
	c := baseChain(t)
	addBranchActivity(t, c, 100)
	idx, node := newSyncIndexer(t, c)
	indexWithout(t, idx, node, c, 4, c.momentums[3].Content[0].Hash)
	forgetUndo(t, 4)

	cfg := testPool.Config()
	cfg.MinConns, cfg.MaxConns = 0, 1
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := NewIndexer(idx.client(), pool, zap.NewNop()).Backfill(ctx); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
}

func TestIntegration_Backfill_LeavesCompleteMomentumsAlone(t *testing.T) {
	c := baseChain(t)
	addBranchActivity(t, c, 100)
	idx, _ := newSyncIndexer(t, c)
	ctx := context.Background()
	mustCatchUp(t, idx, 5)
	want := dumpTables(t)

	if err := idx.Backfill(ctx); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if err := idx.backfillMomentum(ctx, c.momentums[3]); err != nil {
		t.Fatalf("backfill of a complete momentum: %v", err)
	}
	if err := idx.processMomentum(ctx, c.momentums[3], processOptions{}); err == nil {
		t.Error("indexing an existing height again succeeded")
	}
	diffTables(t, dumpTables(t), want)
}

// Repairs write rows the undo log has older copies of. A reorganization after
// the repair must not bring those back.
func TestIntegration_Reorg_KeepsEarlierRepairs(t *testing.T) {
	ctx := context.Background()
	base := baseChain(t)
	addBranchActivity(t, base, 100)
	addRewardActivity(t, base, 250)
	forkHeight := len(base.momentums)
	loser, winner := base.fork(forkHeight, 1000), base.fork(forkHeight, 2000)
	addRewardActivity(t, loser, 7)
	addRewardActivity(t, winner, 9)
	winner.momentum()

	idx, _ := newSyncIndexer(t, winner)
	mustCatchUp(t, idx, uint64(len(winner.momentums)))
	want := dumpTables(t)

	const height = 4
	for _, lost := range base.momentums[height-1].Content {
		t.Run(lost.Hash.String()[:8], func(t *testing.T) {
			idx, node := newSyncIndexer(t, loser)
			indexWithout(t, idx, node, loser, height, lost.Hash)
			forgetUndo(t, forkHeight)
			if err := idx.Backfill(ctx); err != nil {
				t.Fatalf("Backfill: %v", err)
			}
			mustCatchUp(t, idx, uint64(len(loser.momentums)))
			if _, err := idx.repos.Reward.Rebuild(ctx); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			mustCatchUp(t, idx, uint64(len(loser.momentums)))

			node.set(winner)
			mustCatchUp(t, idx, uint64(len(winner.momentums)))
			diffTables(t, dumpTables(t), want)
		})
	}
}

// Without every block between a claim and its payout, and the links between
// them, the reward would go unnoticed.
func TestIntegration_RebuildRefusesIncompleteBlocks(t *testing.T) {
	for _, tt := range []struct{ name, damage, wantErr string }{
		{"lost momentum with the claim", `WITH m AS (DELETE FROM momentums WHERE height = 2)
			DELETE FROM account_blocks WHERE momentum_height = 2`, "1 momentums are missing or incomplete"},
		{"lost claim", `DELETE FROM account_blocks WHERE method = 'CollectReward'`, "1 momentums are missing or incomplete"},
		{"lost link", `UPDATE account_blocks SET descendant_of = '' WHERE method = 'Mint'`, "1 contract sends have no parent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newScriptedChain()
			c.momentum()
			addRewardActivity(t, c, 250)
			idx, _ := newSyncIndexer(t, c)
			mustCatchUp(t, idx, 5)
			forgetUndo(t, 5)
			if _, err := testPool.Exec(context.Background(), tt.damage); err != nil {
				t.Fatal(err)
			}
			before := dumpTables(t)
			if _, err := idx.repos.Reward.Rebuild(context.Background()); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Rebuild error = %v, want %q", err, tt.wantErr)
			}
			diffTables(t, dumpTables(t), before)
		})
	}
}

// Balances and token supplies come from the node's frontier. An indexer that is
// one momentum behind copies the abandoned branch's values into the last common
// momentum, and nothing on the new branch may ever overwrite them.
func TestIntegration_Reorg_RefreshesStateReadFromNode(t *testing.T) {
	supply := func(n int64) *sdkembedded.Token {
		return &sdkembedded.Token{
			Name: "QSR", Symbol: "QSR", Owner: types.TokenContract, TokenStandard: types.QsrTokenStandard,
			TotalSupply: big.NewInt(n), MaxSupply: big.NewInt(2000),
		}
	}
	base := baseChain(t)
	pending := base.userSend(carol, alice, types.ZnnTokenStandard, 1, nil)
	burn := base.userSend(carol, types.TokenContract, types.QsrTokenStandard, 1, encode(t, "token", "Burn"))
	base.momentum(burn)
	base.momentum(base.contractReceive(burn, callOK), pending, base.userSend(carol, bob, types.ZnnTokenStandard, 1, nil))
	forkHeight := len(base.momentums)

	loser, winner := base.fork(forkHeight, 1000), base.fork(forkHeight, 2000)
	loser.tokens[types.QsrTokenStandard] = supply(900)
	lostBurn := loser.userSend(carol, types.TokenContract, types.QsrTokenStandard, 100, encode(t, "token", "Burn"))
	loser.momentum(lostBurn)
	loser.momentum(loser.contractReceive(lostBurn, callOK), loser.userReceive(pending))
	winner.tokens[types.QsrTokenStandard] = supply(1000)
	for n := 0; n < 3; n++ {
		winner.momentum(winner.userSend(alice, bob, types.ZnnTokenStandard, 1, nil))
	}

	idx, _ := newSyncIndexer(t, winner)
	mustCatchUp(t, idx, uint64(len(winner.momentums)))
	want := dumpTables(t)

	idx, node := newSyncIndexer(t, loser)
	mustCatchUp(t, idx, uint64(len(loser.momentums)))
	node.set(winner)
	mustCatchUp(t, idx, uint64(len(winner.momentums)))
	diffTables(t, dumpTables(t), want)
}

// Another process may roll momentums back between two steps of the catch-up.
func TestIntegration_CatchUp_NoticesThatTheTipMoved(t *testing.T) {
	c := baseChain(t)
	addBranchActivity(t, c, 100)
	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, 5)
	want := dumpTables(t)

	for _, tt := range []struct{ name, change string }{
		{"rolled back", `SELECT rollback_momentums(2)`},
		{"replaced at the same height", `UPDATE momentums SET hash = 'other' WHERE height = 3 RETURNING 1`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			idx, node := newSyncIndexer(t, c)
			var once sync.Once
			node.onCall = func(method string) {
				// Called for the first block of momentum 4, when the tip is known to be 3.
				if method == "ledger.getAccountBlockByHash" && queryInt(t, `SELECT COUNT(*) FROM momentums`) == 3 {
					once.Do(func() { queryInt(t, tt.change) })
				}
			}
			mustCatchUp(t, idx, 5)
			diffTables(t, dumpTables(t), want)
		})
	}
}

func TestIntegration_CatchUp_WaitsForARepair(t *testing.T) {
	c := baseChain(t)
	idx, _ := newSyncIndexer(t, c)
	ctx := context.Background()
	mustCatchUp(t, idx, 3)
	c.momentum()

	tip, release, err := idx.beginRepair(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tip != 0 {
		t.Errorf("tip = %d, want 0: the undo log covers the whole chain", tip)
	}
	done := make(chan error, 1)
	go func() {
		_, err := idx.catchUp(ctx)
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for queryInt(t, `SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("catch-up never waited for the repair")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := queryInt(t, `SELECT COUNT(*) FROM momentums`); n != 0 {
		t.Errorf("%d momentums written during the repair", n)
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("catchUp: %v", err)
	}
	if n := queryInt(t, `SELECT MAX(height) FROM momentums`); n != 4 {
		t.Errorf("height = %d, want 4", n)
	}
}

// The pillar contract sees a registration it handled earlier in the momentum.
func TestIntegration_DelegationToPillarOfTheSameMomentum(t *testing.T) {
	c := newScriptedChain()
	c.momentum()
	register := c.userSend(bob, types.PillarContract, types.ZnnTokenStandard, 15000,
		encode(t, "pillar", "Register", "new-pillar", bob, bob, uint8(10), uint8(90)))
	delegate := c.userSend(alice, types.PillarContract, types.ZnnTokenStandard, 0, encode(t, "pillar", "Delegate", "new-pillar"))
	c.momentum(register, delegate)
	c.momentum(c.contractReceive(register, callOK), c.contractReceive(delegate, callOK))

	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, 3)
	if n := queryInt(t, `SELECT COUNT(*) FROM delegations d
		JOIN accounts a ON a.address = d.delegator_address AND a.delegate = d.pillar_owner_address
		WHERE a.address = $1 AND a.delegate = $2`, alice.String(), bob.String()); n != 1 {
		t.Error("delegation not recorded")
	}
}

func TestIntegration_Ptlc_Lifecycle(t *testing.T) {
	c := newScriptedChain()
	c.momentum()
	create := c.userSend(alice, types.ParseAddressPanic(models.PtlcAddress), types.ZnnTokenStandard, 42,
		encode(t, "ptlc", "CreateWithReclaimLock", int64(1800000000), uint8(1), []byte{0xaa, 0xbb}, bob, uint8(0), []byte{0xcc}))
	plain := c.userSend(alice, types.ParseAddressPanic(models.PtlcAddress), types.ZnnTokenStandard, 43,
		encode(t, "ptlc", "Create", int64(1800000000), uint8(2), []byte{0xdd}, bob))
	c.momentum(create, plain)
	c.momentum(c.contractReceive(create, callOK), c.contractReceive(plain, callOK))
	unlock := c.userSend(bob, types.ParseAddressPanic(models.PtlcAddress), types.ZnnTokenStandard, 0,
		encode(t, "ptlc", "Unlock", create.Hash, []byte{0x01, 0x02}))
	c.momentum(unlock)
	c.momentum(c.contractReceive(unlock, callOK))

	idx, _ := newSyncIndexer(t, c)
	mustCatchUp(t, idx, 5)
	got, err := idx.repos.Ptlc.GetByID(context.Background(), create.Hash.String())
	if err != nil {
		t.Fatal(err)
	}
	want := &models.Ptlc{
		ID: create.Hash.String(), TimeLockedAddress: alice.String(), DestinationAddress: bob.String(),
		TokenStandard: models.ZnnTokenStandard, Amount: 42, ExpirationTimestamp: 1800000000,
		PointType: 1, PointLock: "aabb", ReclaimPointType: 0, ReclaimPointLock: "cc",
		Status: int16(models.PtlcStatusUnlocked), Signature: "0102",
		CreationMomentumHeight: 3, CreationMomentumTimestamp: 1700000030,
		SettleMomentumHeight: 5, SettleMomentumTimestamp: 1700000050,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ptlc:\n got %+v\nwant %+v", got, want)
	}
	if n := queryInt(t, `SELECT COUNT(*) FROM account_blocks WHERE (hash = $1 AND input->>'pointLock' = 'aabb' AND input->>'reclaimPointLock' = 'cc')
		OR (hash = $2 AND input->>'signature' = '0102')`, create.Hash.String(), unlock.Hash.String()); n != 2 {
		t.Error("account_blocks.input does not hold the locks and signature as hex")
	}
	other, err := idx.repos.Ptlc.GetByID(context.Background(), plain.Hash.String())
	if err != nil {
		t.Fatal(err)
	}
	if other.ReclaimPointType != models.PtlcNoReclaimLock || other.Status != int16(models.PtlcStatusActive) {
		t.Errorf("plain ptlc = %+v, want active with no reclaim lock", other)
	}
}
