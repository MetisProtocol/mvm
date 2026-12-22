package eth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/common/hexutil"
	"github.com/MetisProtocol/mvm/l2geth/consensus/ethash"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/rawdb"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/core/vm"
	"github.com/MetisProtocol/mvm/l2geth/eth/downloader"
	"github.com/MetisProtocol/mvm/l2geth/eth/tracers/live"
	"github.com/MetisProtocol/mvm/l2geth/event"
	"github.com/MetisProtocol/mvm/l2geth/internal/ethapi"
	"github.com/MetisProtocol/mvm/l2geth/p2p"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/MetisProtocol/mvm/l2geth/rpc"
	"github.com/ethereum/go-ethereum/crypto"
)

// importTraceBroadcast sends the block through the protocol handler and
// fetcher and waits for the rollup notification following a successful import.
func importTraceBroadcast(t *testing.T, eth *Ethereum, block *types.Block) {
	t.Helper()
	chain := eth.blockchain
	inserted := make(chan *types.Block, 1)
	pm, err := NewProtocolManager(chain.Config(), nil, downloader.FullSync, DefaultConfig.NetworkId, new(event.TypeMux), new(testTxPool), eth.engine, chain, eth.chainDb, 1, nil, nil, inserted, nil)
	if err != nil {
		t.Fatal(err)
	}
	pm.Start(2)
	defer pm.Stop()
	peer, disconnected := newTestPeer("trace", eth64, pm, true)
	defer peer.close()
	td := new(big.Int).Add(chain.GetTd(block.ParentHash(), block.NumberU64()-1), block.Difficulty())
	if err := p2p.Send(peer.app, NewBlockMsg, newBlockData{Block: block, TD: td}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-inserted:
		if got.Hash() != block.Hash() {
			t.Fatalf("imported %s, want %s", got.Hash(), block.Hash())
		}
	case err := <-disconnected:
		t.Fatalf("peer disconnected: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("broadcast block was not imported")
	}
}

// Execute the same block without hooks in GenerateChain, during import with
// hooks, and through both RPC paths. The first two txs each emit logs before
// and after an identity precompile and a nested call which logs and reverts.
func TestLiveTraceMatchesRPC(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	outer, inner := common.HexToAddress("0x100"), common.HexToAddress("0x101")
	spec := core.Genesis{Config: params.AllEthashProtocolChanges, Alloc: core.GenesisAlloc{
		sender: {Balance: big.NewInt(10_000_000)},
		outer:  {Balance: new(big.Int), Code: common.FromHex("60006000a060006000600060006000600461fffff1506000600060006000600061010161fffff15060006000a000")},
		inner:  {Balance: new(big.Int), Code: common.FromHex("60006000a060006000fd")},
	}}
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	genesis := spec.MustCommit(db)
	engine := ethash.NewFaker()
	chain, err := core.NewBlockChain(db, nil, spec.Config, engine, vm.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	dir := t.TempDir()
	if err = live.Attach(chain, "callTracer", fmt.Sprintf(`{"path":%q,"withLog":true}`, dir)); err != nil {
		t.Fatal(err)
	}
	blocks, receipts := core.GenerateChain(spec.Config, genesis, engine, db, 1, func(_ int, b *core.BlockGen) {
		for i, to := range []common.Address{outer, outer, inner} {
			tx := types.NewTransaction(uint64(i), to, new(big.Int), 200000, big.NewInt(1), nil)
			tx.SetL1BlockNumber(1)
			tx.SetL1Timestamp(10)
			tx, err = types.SignTx(tx, types.NewEIP155Signer(spec.Config.ChainID), key)
			if err != nil {
				t.Fatal(err)
			}
			b.AddTx(tx)
		}
	})
	block := blocks[0]
	// A block that fails post-execution validation must never be published.
	bad := block.Header()
	bad.Root[0] ^= 1
	if _, err = chain.InsertChain(types.Blocks{block.WithSeal(bad)}); err == nil {
		t.Fatal("invalid block accepted")
	}
	backend := &Ethereum{blockchain: chain, engine: engine, chainDb: db}
	importTraceBroadcast(t, backend, block)
	if chain.CurrentBlock().Hash() != block.Hash() {
		t.Fatal("wrong head after import")
	}
	got := chain.GetReceiptsByHash(block.Hash())
	if len(got) != 3 || types.DeriveSha(got) != block.ReceiptHash() {
		t.Fatal("receipt root changed")
	}
	api := NewPrivateDebugAPI(backend)
	name := "callTracer"
	cfg := &TraceConfig{Tracer: &name, TracerConfig: json.RawMessage(`{"withLog":true}`)}
	blockTraces, err := api.TraceBlockByHash(t.Context(), block.Hash(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	txHash := block.Transactions()[1].Hash()
	single, err := api.TraceTransaction(t.Context(), txHash, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(single.(json.RawMessage), blockTraces[1].Result.(json.RawMessage)) {
		t.Fatal("transaction and block replay differ")
	}
	server := rpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("debug", api); err != nil {
		t.Fatal(err)
	}
	client := rpc.DialInProc(server)
	defer client.Close()
	events := make(chan *blockTraceResult, 1)
	sub, err := client.Subscribe(t.Context(), "debug", events, "traceChain", "0x0", "latest", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	select {
	case event := <-events:
		want, _ := json.Marshal(blockTraces)
		actual, _ := json.Marshal(event.Traces)
		var a, b any
		if event.Hash != block.Hash() || json.Unmarshal(want, &a) != nil || json.Unmarshal(actual, &b) != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("traceChain differs from traceBlock: %s", actual)
		}
	case err := <-sub.Err():
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("missing chain trace")
	}

	legacy := "callTracerLegacy"
	if _, err := api.TraceTransaction(t.Context(), txHash, &TraceConfig{Tracer: &legacy}); err != nil {
		t.Fatal(err)
	}
	result, err := api.TraceTransaction(t.Context(), txHash, nil)
	if err != nil || len(result.(*ethapi.ExecutionResult).StructLogs) == 0 {
		t.Fatalf("default tracing: %v", err)
	}
	timeout := "0s"
	if _, err := api.TraceTransaction(t.Context(), txHash, &TraceConfig{Tracer: &name, Timeout: &timeout}); !errors.Is(err, errTraceTimeout) {
		t.Fatalf("timeout: %v", err)
	}
	chain.Stop()
	data, err := os.ReadFile(filepath.Join(dir, "trace-000001.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		BlockHash  common.Hash
		ParentHash common.Hash
		Canonical  bool
		Traces     []struct {
			TxIndex hexutil.Uint
			TxHash  common.Hash
			Result  json.RawMessage
		}
	}
	if err = json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	if !row.Canonical || row.BlockHash != block.Hash() || row.ParentHash != genesis.Hash() || len(row.Traces) != 3 {
		t.Fatalf("bad archive: %s", data)
	}
	for i, tx := range row.Traces {
		if int(tx.TxIndex) != i || tx.TxHash != block.Transactions()[i].Hash() || blockTraces[i].Error != "" || !bytes.Equal(tx.Result, blockTraces[i].Result.(json.RawMessage)) {
			t.Fatalf("trace %d: disk %s, rpc %+v", i, tx.Result, blockTraces[i])
		}
		var root struct {
			Gas, GasUsed hexutil.Uint64
			Error        string
			Calls        []struct {
				Error string
				Logs  []any
			}
			Logs []struct{ Index, Position hexutil.Uint }
		}
		if err := json.Unmarshal(tx.Result, &root); err != nil {
			t.Fatal(err)
		}
		if root.Gas != 200000 || uint64(root.GasUsed) != receipts[0][i].GasUsed || got[i].GasUsed != receipts[0][i].GasUsed {
			t.Fatalf("gas mismatch at %d: %s", i, tx.Result)
		}
		if i == 2 {
			if root.Error != "execution reverted" || len(root.Logs) != 0 || got[i].Status != types.ReceiptStatusFailed {
				t.Fatalf("failed root: %s", tx.Result)
			}
		} else if len(root.Calls) != 2 || root.Calls[1].Error != "execution reverted" || len(root.Calls[1].Logs) != 0 || len(root.Logs) != 2 || int(root.Logs[0].Index) != 2*i || root.Logs[1].Position != 2 || len(got[i].Logs) != 2 {
			t.Fatalf("incorrect log attribution: %s", tx.Result)
		}
	}
}

// The rollup transaction hash excludes its L1 metadata. Cold RPC reads
// must use the sender at each position, even for concurrent requests.
func TestLiveTraceDuplicateHashAfterRestart(t *testing.T) {
	cfg := params.AllEthashProtocolChanges
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	genesis := (&core.Genesis{Config: cfg}).MustCommit(db)
	engine := ethash.NewFaker()
	defer engine.Close()
	open := func() *core.BlockChain {
		chain, err := core.NewBlockChain(db, nil, cfg, engine, vm.Config{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return chain
	}
	chain := open()
	defer chain.Stop()
	dir := t.TempDir()
	if err := live.Attach(chain, "callTracer", fmt.Sprintf(`{"path":%q}`, dir)); err != nil {
		t.Fatal(err)
	}
	senders := []common.Address{{1}, {2}}
	// A preceding block lets the importer prefetch the repeated transactions
	// while it validates and executes the batch.
	blocks, _ := core.GenerateChain(cfg, genesis, engine, db, 2, func(n int, b *core.BlockGen) {
		if n == 0 {
			return
		}
		for i, from := range senders {
			tx := types.NewTransaction(0, common.Address{3}, new(big.Int), 40000, new(big.Int), nil)
			index := uint64(i)
			tx.SetTransactionMeta(types.NewTransactionMeta(big.NewInt(1), 10, &from, types.QueueOriginL1ToL2, &index, &index, nil))
			b.AddTx(tx)
		}
	})
	if _, err := chain.InsertChain(blocks); err != nil {
		t.Fatal(err)
	}
	chain.Stop()
	data, err := os.ReadFile(filepath.Join(dir, "trace-000001.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		Traces []struct {
			TxHash common.Hash
			Result json.RawMessage
		}
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
	if len(lines) != 2 || json.Unmarshal(lines[1], &row) != nil {
		t.Fatalf("expected exactly one record per executed block: %s", data)
	}
	if len(row.Traces) != 2 || row.Traces[0].TxHash != row.Traces[1].TxHash {
		t.Fatalf("expected two traces for the same hash: %s", data)
	}
	chain = open()
	defer chain.Stop()
	api := NewPrivateDebugAPI(&Ethereum{blockchain: chain, engine: engine, chainDb: db})
	name := "callTracer"
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			results, err := api.TraceBlockByHash(t.Context(), blocks[1].Hash(), &TraceConfig{Tracer: &name})
			if err != nil || len(results) != len(senders) {
				t.Errorf("trace block: %v, %d results", err, len(results))
				return
			}
			for i, sender := range senders {
				var frame struct{ From common.Address }
				want := row.Traces[i].Result
				if err := json.Unmarshal(want, &frame); err != nil || frame.From != sender ||
					results[i].Error != "" || !bytes.Equal(want, results[i].Result.(json.RawMessage)) {
					t.Errorf("trace %d: sender %s, disk %s, rpc %+v", i, sender, want, results[i])
				}
			}
		})
	}
	wg.Wait()
}

func TestLiveTraceReexecSideChain(t *testing.T) {
	cfg := params.AllEthashProtocolChanges
	db, forkDB := rawdb.NewMemoryDatabase(), rawdb.NewMemoryDatabase()
	defer db.Close()
	defer forkDB.Close()
	spec := &core.Genesis{Config: cfg}
	genesis := spec.MustCommit(db)
	spec.MustCommit(forkDB)
	engine := ethash.NewFaker()
	defer engine.Close()
	chain, err := core.NewBlockChain(db, nil, cfg, engine, vm.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	main, _ := core.GenerateChain(cfg, genesis, engine, db, 1, nil)
	if _, err := chain.InsertChain(main); err != nil {
		t.Fatal(err)
	}
	// Store only the side block, without its trie, as after pruning.
	fork, _ := core.GenerateChain(cfg, genesis, engine, forkDB, 1, func(_ int, b *core.BlockGen) {
		tx := types.NewTransaction(0, common.Address{3}, new(big.Int), 40000, new(big.Int), nil)
		from := common.Address{1}
		tx.SetTransactionMeta(types.NewTransactionMeta(big.NewInt(1), 10, &from, types.QueueOriginL1ToL2, nil, nil, nil))
		b.AddTx(tx)
	})
	rawdb.WriteBlock(db, fork[0])
	if chain.HasState(fork[0].Root()) {
		t.Fatal("expected missing side chain state")
	}
	api := NewPrivateDebugAPI(&Ethereum{blockchain: chain, engine: engine, chainDb: db})
	state, err := api.computeStateDB(fork[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := state.IntermediateRoot(true); got != fork[0].Root() {
		t.Fatalf("regenerated %s, want %s (canonical %s)", got, fork[0].Root(), main[0].Root())
	}
}
