package native

import (
	"math/big"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/rawdb"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/core/vm"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/MetisProtocol/mvm/l2geth/rollup/dump"
	"github.com/MetisProtocol/mvm/l2geth/rollup/rcfg"
	"github.com/MetisProtocol/mvm/l2geth/tests"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestCallTracerL1Creation(t *testing.T) {
	cfg := *params.AllEthashProtocolChanges
	cfg.ChainID = big.NewInt(10)
	deployer := rcfg.SystemAddressDeployers[10][0]
	header := &types.Header{Number: big.NewInt(1)}
	for _, denied := range []bool{false, true} {
		alloc := core.GenesisAlloc{}
		if denied {
			alloc[dump.OvmWhitelistAddress] = core.GenesisAccount{Balance: new(big.Int), Storage: map[common.Hash]common.Hash{{}: {1}}}
		}
		db := tests.MakePreState(rawdb.NewMemoryDatabase(), alloc)
		tx := types.NewContractCreation(0, new(big.Int), 120000, new(big.Int), []byte{0})
		tx.SetTransactionMeta(types.NewTransactionMeta(big.NewInt(1), 10, &deployer, types.QueueOriginL1ToL2, nil, nil, nil))
		trace := NewBlock(CallConfig{}, 4096)
		db.Prepare(tx.Hash(), common.Hash{}, 0)
		receipt, err := core.ApplyTransaction(&cfg, nil, &common.Address{}, new(core.GasPool).AddGas(tx.Gas()), db, header, tx, new(uint64), vm.Config{Hooks: trace.Hooks})
		if err != nil || len(trace.Traces) != 1 {
			t.Fatalf("err=%v trace=%+v", err, trace.Results)
		}
		root := trace.Traces[0].Result.(*callFrame)
		if root.From != deployer || root.Type != "CREATE" || uint64(root.GasUsed) != receipt.GasUsed {
			t.Fatalf("wrong L1 creation: %+v", root)
		}
		if denied {
			if root.Error != "execution reverted" || root.To != nil || root.RevertReason == "" {
				t.Fatalf("whitelist rejection: %+v", root)
			}
		} else if root.To == nil || *root.To != rcfg.SystemAddress0 || receipt.ContractAddress != *root.To {
			t.Fatalf("system creation: %+v", root)
		}
	}
}

func TestCallTracerPreShanghaiFeeFailure(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	cfg := *params.AllEthashProtocolChanges
	cfg.ShanghaiBlock = nil
	state := tests.MakePreState(rawdb.NewMemoryDatabase(), core.GenesisAlloc{
		from: {Balance: big.NewInt(1_000_000)},
		rcfg.L2GasPriceOracleAddress: {Balance: new(big.Int), Storage: map[common.Hash]common.Hash{
			rcfg.L1GasPriceSlot: common.BigToHash(big.NewInt(1000)), rcfg.ScalarSlot: common.BigToHash(big.NewInt(1)),
		}},
	})
	trace := NewBlock(CallConfig{}, 4096)
	tx := types.NewTransaction(0, common.Address{2}, new(big.Int), 30000, big.NewInt(1), nil)
	tx, err = types.SignTx(tx, types.NewEIP155Signer(cfg.ChainID), key)
	if err != nil {
		t.Fatal(err)
	}
	state.Prepare(tx.Hash(), common.Hash{}, 0)
	receipt, err := core.ApplyTransaction(&cfg, nil, &common.Address{}, new(core.GasPool).AddGas(tx.Gas()), state, &types.Header{Number: big.NewInt(1)}, tx, new(uint64), vm.Config{Hooks: trace.Hooks})
	if err != nil || len(trace.Traces) != 1 {
		t.Fatalf("err=%v trace=%+v", err, trace.Results)
	}
	root := trace.Traces[0].Result.(*callFrame)
	if root.Type != "CALL" || root.Error != "out of gas" || receipt.Status != types.ReceiptStatusFailed || uint64(root.GasUsed) != receipt.GasUsed {
		t.Fatalf("expected a single failed root: %+v", root)
	}
}

func TestCallTracerDuplicateHash(t *testing.T) {
	db := tests.MakePreState(rawdb.NewMemoryDatabase(), core.GenesisAlloc{})
	header := &types.Header{Number: big.NewInt(1)}
	trace := NewBlock(CallConfig{}, 4096)
	gp := new(core.GasPool).AddGas(100000)
	for i := 0; i < 2; i++ {
		from := common.Address{byte(i + 1)}
		tx := types.NewTransaction(0, common.Address{3}, new(big.Int), 40000, new(big.Int), nil)
		tx.SetTransactionMeta(types.NewTransactionMeta(big.NewInt(1), 10, &from, types.QueueOriginL1ToL2, nil, nil, nil))
		db.Prepare(tx.Hash(), common.Hash{}, i)
		if _, err := core.ApplyTransaction(params.AllEthashProtocolChanges, nil, &common.Address{}, gp, db, header, tx, new(uint64), vm.Config{Hooks: trace.Hooks}); err != nil {
			t.Fatal(err)
		}
	}
	if len(trace.Traces) != 2 || trace.Traces[0].Hash != trace.Traces[1].Hash {
		t.Fatalf("duplicate hash: %+v", trace.Results)
	}
	for i, result := range trace.Traces {
		if int(result.Index) != i || result.Result.(*callFrame).From != (common.Address{byte(i + 1)}) {
			t.Fatalf("wrong L1 origin or index: %+v", result)
		}
	}
}

func TestCallTracerOnlyTopCall(t *testing.T) {
	tracer := NewCallTracer(CallConfig{OnlyTopCall: true, WithLog: true})
	h := tracer.Hooks()
	address := common.Address{1}
	h.OnTxStart(100000)
	h.OnEnter(0, byte(vm.CALL), address, address, nil, 79000, big.NewInt(1))
	h.OnEnter(1, byte(vm.CALL), address, address, nil, 10000, new(big.Int))
	h.OnLog(&types.Log{Index: 0})
	h.OnExit(1, nil, 500, nil, false)
	h.OnLog(&types.Log{Index: 1})
	h.OnExit(0, nil, 1000, nil, false)
	h.OnTxEnd(&types.Receipt{GasUsed: 22000}, nil)
	f, err := tracer.result()
	if err != nil || len(f.Calls) != 0 || len(f.Logs) != 1 || f.Logs[0].Index != 1 {
		t.Fatalf("top frame: %+v, %v", f, err)
	}
}
