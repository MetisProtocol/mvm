package miner

import (
	"math/big"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/consensus/clique"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/rawdb"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/core/vm"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/MetisProtocol/mvm/l2geth/rollup"
	"github.com/MetisProtocol/mvm/l2geth/rollup/dump"
	"github.com/MetisProtocol/mvm/l2geth/rollup/rcfg"
)

func TestMetisBalanceResetBlockExecution(t *testing.T) {
	oldFork, oldDeSeq := params.MetisMainnetBalanceResetBlock, rcfg.DeSeqBlock
	t.Cleanup(func() { params.MetisMainnetBalanceResetBlock, rcfg.DeSeqBlock = oldFork, oldDeSeq })
	params.MetisMainnetBalanceResetBlock = big.NewInt(1)

	// Use a local Clique genesis for the backing store. Its hash differs from
	// the Andromeda genesis checkpoint. Both execution paths use Andromeda rules.
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	cfg := *params.AllCliqueProtocolChanges
	cfg.ShanghaiBlock = big.NewInt(0)
	target := params.MetisBalanceResetAccounts()[0]
	supplySlot := common.HexToHash("0x02")
	genesis := core.Genesis{
		Config: &cfg, ExtraData: make([]byte, 32+common.AddressLength+65),
		Alloc: core.GenesisAlloc{
			common.Address{}: {Balance: big.NewInt(params.MetisZeroAddressCorrectionWei)},
			testBankAddress:  {Balance: big.NewInt(100_000)},
			target:           {Balance: big.NewInt(99)},
			dump.OvmEthAddress: {Balance: new(big.Int), Code: []byte{0x00}, Storage: map[common.Hash]common.Hash{
				supplySlot: common.BigToHash(big.NewInt(100_099)),
			}},
		},
	}
	parent := genesis.MustCommit(db)
	engine := clique.New(cfg.Clique, db)
	chain, err := core.NewBlockChain(db, nil, &cfg, engine, vm.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	syncService, err := rollup.NewSyncService(t.Context(), rollup.Config{}, nil, chain, db, make(chan *types.Block))
	if err != nil {
		t.Fatal(err)
	}
	defer syncService.Stop()
	mainnet := cfg
	mainnet.ChainID = params.MetisMainnetChainID
	w := &worker{config: testConfig, chain: chain, chainConfig: &mainnet, engine: engine, eth: &testWorkerBackend{syncService: syncService}}
	processor := core.NewStateProcessor(&mainnet, chain, engine)
	for _, count := range []int{1, 2} {
		// Credit the same address in every transaction. Reapplying the reset
		// between transactions or after execution would destroy a new credit.
		var txs []*types.Transaction
		for i := 0; i < count; i++ {
			tx := types.NewTransaction(uint64(i), target, big.NewInt(7), params.TxGas, big.NewInt(1), nil)
			tx.SetL1BlockNumber(1)
			tx.SetL1Timestamp(10)
			tx, err = types.SignTx(tx, types.NewEIP155Signer(mainnet.ChainID), testBankKey)
			if err != nil {
				t.Fatal(err)
			}
			txs = append(txs, tx)
		}
		if count == 1 {
			rcfg.DeSeqBlock = 2
			err = w.commitNewTx(txs[0])
		} else {
			rcfg.DeSeqBlock = 1
			err = w.commitNewTxDeSeq(txs, 10)
		}
		if err != nil {
			t.Fatal(err)
		}
		block, mined := w.pending()
		if got := mined.GetBalance(target); got.Cmp(big.NewInt(int64(7*count))) != 0 {
			t.Fatalf("%d transactions: balance %v", count, got)
		}
		if got := mined.GetBalance(common.Address{}); got.Sign() != 0 {
			t.Fatalf("zero-address balance %v, want 0", got)
		}
		if got := mined.GetState(dump.OvmEthAddress, supplySlot).Big(); got.Cmp(big.NewInt(100_000)) != 0 {
			t.Fatalf("total supply %v", got)
		}
		replay, err := chain.StateAt(parent.Root())
		if err != nil {
			t.Fatal(err)
		}
		receipts, logs, gas, err := processor.Process(block, replay, vm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if len(receipts) != count || len(logs) != 0 || gas != uint64(count)*params.TxGas {
			t.Fatalf("unexpected receipts=%d logs=%d gas=%d", len(receipts), len(logs), gas)
		}
		if err := chain.Validator().ValidateState(block, replay, receipts, gas); err != nil {
			t.Fatal(err)
		}
	}
}
