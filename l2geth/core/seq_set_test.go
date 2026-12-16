package core

import (
	"crypto/ecdsa"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/core/rawdb"
	"github.com/MetisProtocol/mvm/l2geth/core/state"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestProcessSeqSetBlockSignatures(t *testing.T) {
	bc := &BlockChain{chainConfig: &params.ChainConfig{ChainID: big.NewInt(1088)}}
	db, err := state.New(common.Hash{}, state.NewDatabase(rawdb.NewMemoryDatabase()))
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	contract := bc.Config().MetisSeqSetContract()
	// Epoch zero, signer at keccak256(0 || 103) + 1.
	slot := crypto.Keccak256Hash(common.LeftPadBytes([]byte{103}, 64)).Big()
	db.SetState(contract, common.BigToHash(slot.Add(slot, common.Big1)), common.BytesToHash(crypto.PubkeyToAddress(key.PublicKey).Bytes()))
	sign := func(tx *types.Transaction, k *ecdsa.PrivateKey) *types.Transaction {
		t.Helper()
		sig, err := crypto.Sign(tx.Hash().Bytes(), k)
		if err != nil {
			t.Fatal(err)
		}
		tx.SetSeqSign(&types.SeqSign{R: new(big.Int).SetBytes(sig[:32]), S: new(big.Int).SetBytes(sig[32:64]), V: new(big.Int).SetBytes(sig[64:])})
		return tx
	}
	tx := func(n uint64) *types.Transaction {
		return types.NewTransaction(n, common.Address{}, nil, 21000, nil, nil)
	}
	first, second := sign(tx(1), key), sign(tx(2), key)
	queue := tx(3)
	queue.GetMeta().QueueOrigin = types.QueueOriginL1ToL2
	wrong := sign(tx(4), other)
	copied := tx(5)
	copied.SetSeqSign(first.GetSeqSign())
	bad := sign(tx(6), key)
	bad.GetMeta().V = big.NewInt(256)
	oversized := sign(tx(7), key)
	oversized.GetMeta().S = new(big.Int).Lsh(common.Big1, 256)
	data := make([]byte, seqsetRecommitDataLen)
	copy(data, common.FromHex(seqsetRecommitMethod))
	copy(data[len(data)-20:], crypto.PubkeyToAddress(other.PublicKey).Bytes())
	recommit := func(k *ecdsa.PrivateKey) *types.Transaction {
		return sign(types.NewTransaction(8, contract, nil, 21000, nil, data), k)
	}
	const fork = 23_530_029
	for _, tc := range []struct {
		name   string
		height int64
		txs    types.Transactions
		want   string
	}{
		{"historical first only", fork - 1, types.Transactions{first, tx(9)}, ""},
		{"historical first enqueue", fork - 1, types.Transactions{queue, first}, "enqueue seq sign is null"},
		{"same signer", fork, types.Transactions{first, second}, ""},
		{"mixed", fork, types.Transactions{queue, first, queue, second}, ""},
		{"only enqueues", fork, types.Transactions{queue, queue}, ""},
		{"unsigned tail", fork, types.Transactions{first, queue, tx(9)}, "transaction 2: seq sign is null"},
		{"different signer", fork, types.Transactions{first, wrong}, "incorrect sequencer"},
		{"copied signature", fork, types.Transactions{first, copied}, "incorrect sequencer"},
		{"invalid recovery id", fork, types.Transactions{first, bad}, "invalid sequencer signature"},
		{"oversized scalar", fork, types.Transactions{first, oversized}, "invalid sequencer signature"},
		{"wrong epoch", fork, types.Transactions{queue, wrong}, "seqset signer not match"},
		{"recommit", fork, types.Transactions{recommit(other)}, ""},
		{"wrong recommit", fork, types.Transactions{recommit(key)}, "incorrect sequencer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(tc.height)}).WithBody(tc.txs, nil)
			err := processSeqSetBlock(bc, db, block, &types.Header{Number: big.NewInt(tc.height - 1)})
			if (err != nil) != (tc.want != "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if tc.want == "incorrect sequencer" && !errors.Is(err, ErrIncorrectSequencer) {
				t.Fatalf("unexpected error %v", err)
			}
		})
	}
}
