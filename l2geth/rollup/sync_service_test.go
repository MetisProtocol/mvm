package rollup

import (
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/ethereum/go-ethereum/crypto"
)

type blockSignatureAdapter struct {
	*SeqAdapter
	expected common.Address
}

func (a *blockSignatureAdapter) GetTxSequencer(tx *types.Transaction, height uint64) (common.Address, error) {
	if tx != nil {
		if ok, signer, _, _ := core.DecodeReCommitData(tx.Data()); ok {
			return signer, nil
		}
	}
	return a.expected, nil
}

func TestVerifyBlockSequencer(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.PubkeyToAddress(key.PublicKey)
	adapter := &blockSignatureAdapter{&SeqAdapter{seqContractValidHeight: 1}, addr}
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
	config := &params.ChainConfig{ChainID: big.NewInt(1088)}
	const fork = 23_530_029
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
	data := make([]byte, 4+5*32)
	copy(data, common.FromHex("2c91c679"))
	copy(data[len(data)-20:], addr.Bytes())
	recommit := types.NewTransaction(5, config.MetisSeqSetContract(), nil, 21000, nil, data)
	if err := s.addSeqSignature(recommit); err != nil {
		t.Fatal(err)
	}
	if err := s.verifyBlockSequencer(config, block(fork, recommit)); err != nil {
		t.Fatalf("standalone recommit: %v", err)
	}
	if err := s.verifyBlockSequencer(config, block(fork, queue, recommit)); !errors.Is(err, core.ErrIncorrectSequencer) {
		t.Fatalf("mixed recommit used incoming sequencer: %v", err)
	}
	if err := s.verifyBlockSequencer(config, block(fork, first, second)); !errors.Is(err, core.ErrIncorrectSequencer) {
		t.Fatalf("wrong epoch: %v", err)
	}
}
