package core

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/core/state"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	// MetisSequencerSet.mpcAddress precedes epochs (103) and currentEpochId (104).
	seqsetMPCSlot         = 102
	seqsetRecommitMethod  = ("2c91c679")               // RecommitEpoch is a paid mutator transaction binding the contract method 0x2c91c679, when input data does not has prefix 0x
	seqsetRecommitDataLen = 4 + 32 + 32 + 32 + 32 + 32 // uint256 oldEpochId,uint256 newEpochId, uint256 startBlock,uint256 endBlock, address newSigner
)

type Epoch struct {
	Number     *big.Int       // uint256
	Signer     common.Address // address
	StartBlock *big.Int       // uint256
	EndBlock   *big.Int       // uint256
}

func DecodeReCommitData(data []byte) (bool, common.Address, *big.Int, *big.Int) {
	zeroBigInt := new(big.Int).SetUint64(0)
	if len(data) < seqsetRecommitDataLen {
		return false, common.HexToAddress("0x0"), zeroBigInt, zeroBigInt
	}
	method := hex.EncodeToString(data[0:4])
	startBlock := new(big.Int).SetBytes(data[2*32+4 : 3*32+4])
	endBlock := new(big.Int).SetBytes(data[3*32+4 : 4*32+4])
	signer := common.BytesToAddress(data[4*32+16 : 4*32+36])
	if method == seqsetRecommitMethod {
		return true, signer, startBlock, endBlock
	}
	return false, common.HexToAddress("0x0"), zeroBigInt, zeroBigInt
}

func RecoverSeqAddress(tx *types.Transaction) (common.Address, error) {
	return recoverSeqAddress(tx, false)
}

func recoverSeqAddress(tx *types.Transaction, strict bool) (common.Address, error) {
	// enqueue tx no sign
	if tx.QueueOrigin() == types.QueueOriginL1ToL2 {
		return common.Address{}, errors.New("enqueue seq sign is null")
	}
	seqSign := tx.GetSeqSign()
	if seqSign == nil {
		return common.Address{}, errors.New("seq sign is null")
	}

	if seqSign.S == nil || seqSign.V == nil || seqSign.R.BitLen() > 256 || seqSign.S.BitLen() > 256 {
		return common.Address{}, errors.New("invalid sequencer signature")
	}
	// Legacy recovery truncated V to a byte. Validate before narrowing it.
	if strict && (!seqSign.V.IsUint64() || seqSign.V.Uint64() > 1 || seqSign.R.Sign() < 0 || seqSign.S.Sign() < 0) {
		return common.Address{}, errors.New("invalid sequencer signature")
	}
	var signBytes []byte
	signBytes = append(signBytes, seqSign.R.FillBytes(make([]byte, 32))...)
	signBytes = append(signBytes, seqSign.S.FillBytes(make([]byte, 32))...)
	signBytes = append(signBytes, byte(seqSign.V.Int64()))

	signer, err := crypto.SigToPub(tx.Hash().Bytes(), signBytes)
	if err != nil {
		return common.Address{}, err
	}
	return crypto.PubkeyToAddress(*signer), nil
}

// RecoverBlockSequencer verifies that every non-enqueue transaction is
// signed by the same sequencer. Enqueue-only blocks have no signer.
func RecoverBlockSequencer(txs types.Transactions) (*common.Address, error) {
	if len(txs) == 0 {
		return nil, ErrEmptyBlock
	}
	var signer *common.Address
	for i, tx := range txs {
		if tx.QueueOrigin() == types.QueueOriginL1ToL2 {
			continue
		}
		addr, err := recoverSeqAddress(tx, true)
		if err != nil {
			return nil, fmt.Errorf("transaction %d: %w", i, err)
		}
		if signer == nil {
			signer = &addr
		} else if *signer != addr {
			return nil, fmt.Errorf("transaction %d: %w", i, ErrIncorrectSequencer)
		}
	}
	return signer, nil
}

// StandaloneRecommit returns the incoming signer only for a single
// non-enqueue call to the configured SeqSet contract.
func StandaloneRecommit(txs types.Transactions, seqset common.Address) (common.Address, bool) {
	if len(txs) != 1 || txs[0].QueueOrigin() == types.QueueOriginL1ToL2 || seqset == (common.Address{}) {
		return common.Address{}, false
	}
	if to := txs[0].To(); to == nil || *to != seqset {
		return common.Address{}, false
	}
	ok, incoming, _, _ := DecodeReCommitData(txs[0].Data())
	return incoming, ok
}

// ValidateRecommitSender checks the transaction signature against the MPC
// authorized by the parent state, independently of the sequencer signature.
func (bc *BlockChain) ValidateRecommitSender(parentState *state.StateDB, tx *types.Transaction) error {
	word := parentState.GetState(bc.Config().MetisSeqSetContract(), common.BigToHash(big.NewInt(seqsetMPCSlot)))
	if err := parentState.Error(); err != nil {
		return fmt.Errorf("read SeqSet MPC: %w", err)
	}
	mpc := common.BytesToAddress(word.Bytes())
	sender, err := types.Sender(types.NewEIP155Signer(bc.Config().ChainID), tx)
	if err != nil || mpc == (common.Address{}) || sender != mpc {
		return ErrInvalidRecommitSender
	}
	return nil
}

func processSeqSetBlock(bc *BlockChain, statedb *state.StateDB, block *types.Block, parent *types.Header) error {
	currentBN := new(big.Int).Add(big.NewInt(1), parent.Number)
	if !bc.Config().IsSeqSetPeerEnabled(currentBN) {
		return nil
	}
	// check seqset
	seqsetAddr := bc.Config().MetisSeqSetContract()
	if seqsetAddr == (common.Address{}) {
		return ErrNoSeqSetAddress
	}

	txs := block.Transactions()
	if len(txs) == 0 {
		return ErrEmptyBlock
	}
	if len(txs) == 1 && txs[0].QueueOrigin() == types.QueueOriginL1ToL2 {
		return nil
	}
	var recoverSigner common.Address
	rollupValidationEnabled := bc.Config().IsRollupTxValidationEnabled(currentBN.Uint64())
	if rollupValidationEnabled {
		signer, err := RecoverBlockSequencer(txs)
		if err != nil || signer == nil {
			return err
		}
		recoverSigner = *signer
	} else {
		var err error
		recoverSigner, err = RecoverSeqAddress(txs[0])
		if err != nil {
			return err
		}
	}

	if incoming, ok := StandaloneRecommit(txs, seqsetAddr); ok {
		if rollupValidationEnabled {
			if err := bc.ValidateRecommitSender(statedb, txs[0]); err != nil {
				return err
			}
		}
		if incoming != recoverSigner {
			return ErrIncorrectSequencer
		}
		return nil
	}

	// get currentEpochId, slot index is 104
	currentEpochIdSlot := big.NewInt(104)
	currentEpochId := statedb.GetState(seqsetAddr, common.BytesToHash(currentEpochIdSlot.Bytes())).Big()

	// get epoch, base slot index is 103
	for i, m := currentEpochId.Int64(), 15; i >= 0 && m > 0; {
		epochId := big.NewInt(i)

		epochsSlot := big.NewInt(103)
		numberSlot := crypto.Keccak256Hash(append(common.LeftPadBytes(epochId.Bytes(), 32), common.LeftPadBytes(epochsSlot.Bytes(), 32)...)).Big()
		signerSlot := new(big.Int).Add(numberSlot, common.Big1)
		// startBlockSlot := new(big.Int).Add(signerSlot, common.Big1)
		// endBlockSlot := new(big.Int).Add(startBlockSlot, common.Big1)

		// numberData := statedb.GetState(seqsetAddr, common.BytesToHash(numberSlot.Bytes())).Bytes()
		signerData := statedb.GetState(seqsetAddr, common.BytesToHash(signerSlot.Bytes())).Bytes()
		// startBlockData := statedb.GetState(seqsetAddr, common.BytesToHash(startBlockSlot.Bytes())).Bytes()
		// endBlockData := statedb.GetState(seqsetAddr, common.BytesToHash(endBlockSlot.Bytes())).Bytes()
		if common.BytesToAddress(signerData) == recoverSigner {
			return nil
		}
		i--
		m--
	}
	return fmt.Errorf("seqset signer not match: epoch %s signer %s",
		currentEpochId.String(), recoverSigner.String())
}
