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
	"strings"
	"sync"
	"testing"

	sdkembedded "github.com/0x3639/znn-sdk-go/api/embedded"
	"github.com/0x3639/znn-sdk-go/embedded"
	"github.com/0x3639/znn-sdk-go/rpc_client"
	"github.com/0x3639/znn-sdk-go/utils"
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
		if b, ok := c.blocks[hash]; ok {
			return b
		}
		return nil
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
	got := dumpTables(t)
	for _, table := range journaledTables {
		if !reflect.DeepEqual(got[table], want[table]) {
			t.Errorf("%s after reorg:\n got %s\nwant %s", table,
				strings.Join(got[table], "\n     "), strings.Join(want[table], "\n     "))
		}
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
	c.momentum(revoke)
	c.momentum(c.contractReceive(revoke, callOK))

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
			AND slot_cost_qsr = 160000 AND spawn_timestamp > 0 AND NOT is_revoked`, []any{bob.String(), alice.String()}},
	} {
		if n := queryInt(t, query.sql, query.args...); n != 1 {
			t.Errorf("%s row does not match the contract's state", name)
		}
	}
}

// A pillar has one vote per proposal, whichever way it casts it.
func TestIntegration_VotesBelongToThePillarOwner(t *testing.T) {
	producer := types.ParseAddressPanic("z1qzzpkamentranx3fktyt0pr6kfd00rjpye5y0n")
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

// rewardChain claims a reward and, separately, gets a stake refunded.
func rewardChain(t *testing.T) *scriptedChain {
	t.Helper()
	c := newScriptedChain()
	c.momentum()
	claim := c.userSend(alice, types.StakeContract, types.ZnnTokenStandard, 0, encode(t, "common", "CollectReward"))
	cancel := c.userSend(alice, types.StakeContract, types.ZnnTokenStandard, 0, encode(t, "stake", "Cancel", types.ZeroHash))
	c.momentum(claim, cancel)

	mint := c.send(utils.BlockTypeContractSend, types.StakeContract, types.TokenContract, types.ZnnTokenStandard, 0,
		encode(t, "token", "Mint", types.QsrTokenStandard, big.NewInt(250), alice))
	refund := c.send(utils.BlockTypeContractSend, types.StakeContract, alice, types.ZnnTokenStandard, 999, nil)
	// Parents listed before the blocks they emit, as nodes do: the link to a
	// descendant is written while its own row is still to be inserted.
	c.momentum(c.contractReceive(claim, callOK, mint), mint, c.contractReceive(cancel, callOK, refund), refund)

	payout := c.send(utils.BlockTypeContractSend, types.TokenContract, alice, types.QsrTokenStandard, 250, nil)
	c.momentum(c.contractReceive(mint, callOK, payout), payout)
	c.momentum(c.userReceive(payout), c.userReceive(refund))
	return c
}

func TestIntegration_RewardsAreMintedPayoutsNotRefunds(t *testing.T) {
	c := rewardChain(t)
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

// Repairing an incomplete momentum adds what is missing and nothing else.
func TestIntegration_Backfill_DoesNotDoubleCount(t *testing.T) {
	c := baseChain(t)
	addBranchActivity(t, c, 100)
	idx, _ := newSyncIndexer(t, c)
	ctx := context.Background()

	m := c.momentums[3]
	mustCatchUp(t, idx, uint64(len(c.momentums)))
	if err := idx.backfillMomentum(ctx, m); err != nil {
		t.Fatalf("backfill of a complete momentum: %v", err)
	}
	if err := idx.processMomentum(ctx, m, processOptions{}); err == nil {
		t.Error("indexing an existing height again succeeded")
	}
	if n := queryInt(t, `SELECT znn_sent FROM accounts WHERE address = $1`, alice.String()); n != 200 {
		t.Errorf("znn_sent = %d, want 200", n)
	}

	lost := m.Content[0].Hash.String()
	if _, err := testPool.Exec(ctx, `DELETE FROM account_blocks WHERE hash = $1`, lost); err != nil {
		t.Fatal(err)
	}
	if err := idx.Backfill(ctx); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if n := queryInt(t, `SELECT COUNT(*) FROM account_blocks WHERE momentum_height = 4`); n != int64(len(m.Content)) {
		t.Errorf("momentum 4 has %d blocks, want %d", n, len(m.Content))
	}
	if n := queryInt(t, `SELECT qsr_sent FROM accounts WHERE address = $1`, bob.String()); n != 200 {
		t.Errorf("qsr_sent = %d, want 200: blocks already stored were counted again", n)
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
	other, err := idx.repos.Ptlc.GetByID(context.Background(), plain.Hash.String())
	if err != nil {
		t.Fatal(err)
	}
	if other.ReclaimPointType != models.PtlcNoReclaimLock || other.Status != int16(models.PtlcStatusActive) {
		t.Errorf("plain ptlc = %+v, want active with no reclaim lock", other)
	}
}
