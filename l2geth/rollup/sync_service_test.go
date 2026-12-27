package rollup

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/consensus/ethash"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/rawdb"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/core/vm"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/ethereum/go-ethereum/crypto"
)

type blockSignatureAdapter struct {
	*SeqAdapter
	expected common.Address
}

func newValidationChain(t *testing.T, config *params.ChainConfig, mpc common.Address) *core.BlockChain {
	t.Helper()
	db := rawdb.NewMemoryDatabase()
	genesis := (&core.Genesis{Config: config, Difficulty: big.NewInt(1), Alloc: core.GenesisAlloc{
		config.MetisSeqSetContract(): {Balance: big.NewInt(1), Storage: map[common.Hash]common.Hash{
			common.BigToHash(big.NewInt(102)): common.BytesToHash(mpc.Bytes()),
		}},
	}}).MustCommit(db)
	bc, err := core.NewBlockChain(db, nil, config, ethash.NewFaker(), vm.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bc.Stop)
	parent := genesis.Header()
	parent.Number = big.NewInt(14_095_704)
	rawdb.WriteHeader(db, parent)
	rawdb.WriteCanonicalHash(db, parent.Hash(), parent.Number.Uint64())
	return bc
}

func (a *blockSignatureAdapter) GetTxSequencer(tx *types.Transaction, height uint64) (common.Address, error) {
	if tx != nil {
		if ok, signer, _, _ := core.DecodeReCommitData(tx.Data()); ok {
			return signer, nil
		}
	}
	return a.expected, nil
}

func TestMainnetFeeEnforcement(t *testing.T) {
	for _, tc := range []struct {
		name             string
		chainID          *big.Int
		configured, want bool
	}{
		{"mainnet/default", params.MetisMainnetChainID, false, true},
		{"mainnet/enabled", params.MetisMainnetChainID, true, true},
		{"sepolia/default", params.MetisSepoliaChainID, false, false},
		{"sepolia/enabled", params.MetisSepoliaChainID, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := &params.ChainConfig{ChainID: tc.chainID}
			if got := shouldEnforceFees(chain, tc.configured); got != tc.want {
				t.Fatalf("enforceFees = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVerifyBlockSequencer(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.PubkeyToAddress(key.PublicKey)
	mpc, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	adapter := &blockSignatureAdapter{
		SeqAdapter: &SeqAdapter{seqContractValidHeight: 1, cachedSeqEpoch: new(CachedSeqEpoch)},
		expected:   addr,
	}
	s := &SyncService{seqAdapter: adapter, SeqAddress: addr.Hex(), seqPriv: hex.EncodeToString(crypto.FromECDSA(key)), backend: BackendL1}
	tx := func(n uint64) *types.Transaction {
		return types.NewTransaction(n, common.Address{}, nil, 21000, nil, nil)
	}
	first, second, queue, unsigned := tx(1), tx(2), tx(3), tx(4)
	queue.GetMeta().QueueOrigin = types.QueueOriginL1ToL2
	for _, item := range (types.Transactions{first, second}) {
		if err := s.addSeqSignature(item); err != nil {
			t.Fatal(err)
		}
	}
	config := &params.ChainConfig{ChainID: big.NewInt(59902)}
	const fork = 14_095_705
	block := func(height int64, txs ...*types.Transaction) *types.Block {
		return types.NewBlockWithHeader(&types.Header{Number: big.NewInt(height)}).WithBody(txs, nil)
	}
	if err := s.verifyBlockSequencer(config, block(fork-1, first, unsigned)); err != nil {
		t.Fatal(err)
	}
	for _, verifier := range []bool{false, true} {
		s.verifier = verifier
		if err := s.verifyBlockSequencer(config, block(fork, queue, first, second)); err != nil {
			t.Fatal(err)
		}
		if err := s.verifyBlockSequencer(config, block(fork, queue)); err != nil {
			t.Fatal(err)
		}
		if err := s.verifyBlockSequencer(config, block(fork, first, unsigned)); err == nil || !strings.Contains(err.Error(), "transaction 1: seq sign is null") || unsigned.GetSeqSign() != nil {
			t.Fatalf("verifier %v, unsigned import: %v", verifier, err)
		}
	}
	s.verifier = false
	adapter.expected = common.Address{}
	if err := s.verifyBlockSequencer(config, block(fork, queue)); err == nil || !strings.Contains(err.Error(), "current sequencer incorrect") {
		t.Fatalf("enqueue-only block skipped local eligibility: %v", err)
	}
	s.verifier = true
	s.bc = newValidationChain(t, config, crypto.PubkeyToAddress(mpc.PublicKey))
	data := make([]byte, 4+5*32)
	big.NewInt(fork).FillBytes(data[68:100])
	copy(data, common.FromHex("2c91c679"))
	copy(data[len(data)-20:], addr.Bytes())
	unsignedCall := types.NewTransaction(5, config.MetisSeqSetContract(), nil, 300000, nil, data)
	chainSigner := types.NewEIP155Signer(config.ChainID)
	recommit, err := types.SignTx(unsignedCall, chainSigner, mpc)
	if err != nil {
		t.Fatal(err)
	}
	nonMPC, err := types.SignTx(unsignedCall, chainSigner, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range (types.Transactions{unsignedCall, nonMPC, recommit}) {
		if err := s.addSeqSignature(call); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range (types.Transactions{unsignedCall, nonMPC}) {
		if err := s.verifyBlockSequencer(config, block(fork, call)); !errors.Is(err, core.ErrInvalidRecommitSender) {
			t.Fatalf("unauthorized recommit: %v", err)
		}
	}
	if len(adapter.cachedSeqEpoch.RespanArr) != 0 {
		t.Fatal("invalid recommit updated the epoch cache")
	}
	if err := s.verifyBlockSequencer(config, block(fork+1, recommit)); err == nil || !strings.Contains(err.Error(), "missing parent") {
		t.Fatalf("missing parent: %v", err)
	}
	if err := s.verifyBlockSequencer(config, block(fork, recommit)); err != nil {
		t.Fatalf("standalone recommit: %v", err)
	}
	if starts := adapter.cachedSeqEpoch.RespanArr; len(starts) != 1 || starts[0].Uint64() != fork {
		t.Fatalf("unexpected respan starts: %v", starts)
	}
	if err := s.verifyBlockSequencer(config, block(fork, queue, recommit)); !errors.Is(err, core.ErrIncorrectSequencer) {
		t.Fatalf("mixed recommit used incoming sequencer: %v", err)
	}
	if err := s.verifyBlockSequencer(config, block(fork, first, second)); !errors.Is(err, core.ErrIncorrectSequencer) {
		t.Fatalf("wrong epoch: %v", err)
	}
}

func TestRollupRejectsEmptyBlock(t *testing.T) {
	if _, err := BatchedBlockToBlock(nil, nil); err != errElementNotFound {
		t.Fatalf("missing block: %v", err)
	}
	if _, err := BatchedBlockToBlock(&Block{}, nil); err != core.ErrEmptyBlock {
		t.Fatalf("empty DTL block: %v", err)
	}
	s := new(SyncService)
	config := &params.ChainConfig{ChainID: big.NewInt(59902)}
	for _, height := range []int64{14_095_704, 14_095_705} {
		block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(height)})
		if err := s.verifyBlockSequencer(config, block); err != core.ErrEmptyBlock {
			t.Fatalf("verify height %d: %v", height, err)
		}
		if err := s.applyBlock(block); err != core.ErrEmptyBlock {
			t.Fatalf("apply height %d: %v", height, err)
		}
	}
}

func TestApplyBlockEnqueueSender(t *testing.T) {
	const fork = 14_095_705
	config := &params.ChainConfig{ChainID: big.NewInt(59902)}
	messenger := common.HexToAddress("0x1234")
	target := common.HexToAddress("0x4200")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/enqueue/index/42/59902" {
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"index":42,"target":"%s","origin":"%s","gasLimit":"100000","blockNumber":10,"timestamp":100,"data":"0x0102"}`, target.Hex(), messenger.Hex())
	}))
	defer server.Close()
	db := rawdb.NewMemoryDatabase()
	rawdb.WriteHeadIndex(db, fork-2)
	s := &SyncService{bc: newValidationChain(t, config, common.Address{}), db: db, client: NewClient(server.URL, config.ChainID)}
	index := uint64(42)
	tx := types.NewTransaction(index, target, nil, 100000, nil, []byte{1, 2})
	tx.SetTransactionMeta(&types.TransactionMeta{QueueOrigin: types.QueueOriginL1ToL2, QueueIndex: &index, L1MessageSender: &common.Address{}, L1Timestamp: 200})
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(fork), Time: 200}).WithBody(types.Transactions{tx}, nil)
	if err := s.applyBlock(block); err == nil || !strings.Contains(err.Error(), "L1 message sender") {
		t.Fatalf("invalid enqueue before execution: %v", err)
	}
	if s.GetNextIndex() != fork-1 {
		t.Fatal("invalid enqueue advanced head")
	}
	tx.GetMeta().L1MessageSender = &messenger
	if err := ValidateEnqueues(block.Transactions(), s.client, true); err != nil {
		t.Fatalf("valid sender with different timestamp: %v", err)
	}
}
