package miner

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/consensus/ethash"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/rawdb"
	"github.com/MetisProtocol/mvm/l2geth/core/tracing"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/core/vm"
	"github.com/MetisProtocol/mvm/l2geth/eth/tracers/live"
	"github.com/MetisProtocol/mvm/l2geth/event"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/MetisProtocol/mvm/l2geth/rollup"
	"github.com/MetisProtocol/mvm/l2geth/rollup/dump"
	"github.com/MetisProtocol/mvm/l2geth/rollup/rcfg"
)

func TestLiveTraceSealedBlocks(t *testing.T) {
	old := rcfg.DeSeqBlock
	defer func() { rcfg.DeSeqBlock = old }()
	rcfg.DeSeqBlock = 2
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	cfg := params.AllEthashProtocolChanges
	spec := core.Genesis{Config: cfg, Alloc: core.GenesisAlloc{
		testBankAddress:    {Balance: big.NewInt(1_000_000)},
		dump.OvmEthAddress: {Balance: new(big.Int), Code: []byte{0}},
	}}
	spec.MustCommit(db)
	engine := ethash.NewFaker()
	chain, err := core.NewBlockChain(db, nil, cfg, engine, vm.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	dir := t.TempDir()
	if err := live.Attach(chain, "callTracer", fmt.Sprintf(`{"path":%q}`, dir)); err != nil {
		t.Fatal(err)
	}
	backend := &testWorkerBackend{}
	w := &worker{
		config: testConfig, chain: chain, chainConfig: cfg, engine: engine, eth: backend,
		mux: new(event.TypeMux), running: 1, unconfirmed: newUnconfirmedBlocks(chain, miningLogAtDepth),
		pendingTasks: make(map[common.Hash]*task), taskCh: make(chan *task, 1),
		resultCh: make(chan *types.Block), exitCh: make(chan struct{}),
	}
	mined := w.mux.Subscribe(core.NewMinedBlockEvent{})
	defer mined.Unsubscribe()
	done := make(chan struct{})
	go func() { defer close(done); w.resultLoop() }()
	defer func() { close(w.exitCh); <-done }()
	var nonce uint64
	var sealed types.Blocks
	for _, count := range []int{1, 2} {
		var txs []*types.Transaction
		timestamp := uint64(10 * count)
		for i := 0; i < count; i++ {
			tx := types.NewTransaction(nonce, testUserAddress, big.NewInt(1), params.TxGas, big.NewInt(1), nil)
			nonce++
			tx.SetL1BlockNumber(1)
			tx.SetL1Timestamp(timestamp)
			tx, err = types.SignTx(tx, types.NewEIP155Signer(cfg.ChainID), testBankKey)
			if err != nil {
				t.Fatal(err)
			}
			txs = append(txs, tx)
		}
		if count == 1 {
			err = w.commitNewTx(txs[0])
		} else {
			// Only DeSeq updates the sync service's persisted index.
			var svc *rollup.SyncService
			svc, err = rollup.NewSyncService(t.Context(), rollup.Config{}, nil, chain, db, make(chan *types.Block))
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Stop()
			backend.syncService = svc
			err = w.commitNewTxDeSeq(txs, timestamp)
		}
		if err != nil {
			t.Fatalf("block %d: %v", count, err)
		}
		task := <-w.taskCh
		header := task.block.Header()
		header.Nonce = types.EncodeNonce(123)
		block := task.block.WithSeal(header)
		w.pendingMu.Lock()
		w.pendingTasks[engine.SealHash(header)] = task
		w.pendingMu.Unlock()
		w.resultCh <- block
		<-mined.Chan()
		sealed = append(sealed, block)
	}
	chain.Stop()
	f, err := os.Open(filepath.Join(dir, "trace-000001.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	for _, block := range sealed {
		var row struct {
			BlockHash common.Hash
			Traces    []tracing.TxResult
		}
		if err = dec.Decode(&row); err != nil {
			t.Fatal(err)
		}
		if row.BlockHash != block.Hash() || len(row.Traces) != len(block.Transactions()) {
			t.Fatalf("wrong sealed block: %+v", row)
		}
		for i, tx := range block.Transactions() {
			if row.Traces[i].Hash != tx.Hash() || int(row.Traces[i].Index) != i {
				t.Fatalf("wrong transaction %d: %+v", i, row)
			}
		}
	}
	if dec.More() {
		t.Fatal("unexpected candidate record")
	}
}
