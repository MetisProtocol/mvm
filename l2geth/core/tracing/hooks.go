// Package tracing defines execution callbacks shared by the EVM and trace consumers.
package tracing

import (
	"math/big"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/common/hexutil"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
)

// Hooks receive borrowed EVM data. Consumers must copy any retained inputs.
// A frame may return without running any bytecode, including on a failed call.
type Hooks struct {
	OnTxStart func(gasLimit uint64)
	OnTxEnd   func(receipt *types.Receipt, err error)
	OnEnter   func(depth int, op byte, from, to common.Address, input []byte, gas uint64, value *big.Int)
	OnExit    func(depth int, output []byte, gasUsed uint64, err error, reverted bool)
	OnLog     func(*types.Log)
}

// A Block belongs to one execution attempt. Only the immutable results travel
// with a sealing task, so a worker can keep appending transactions to its work.
type Block struct {
	Hooks *Hooks
	Results
}

// Results holds the completed calls of one block and their estimated memory cost.
// Err reports a collection failure, independent of transaction execution.
type Results struct {
	Traces []TxResult
	Bytes  uint64
	Err    error
}

// TxResult identifies an execution by its index within the enclosing block.
type TxResult struct {
	Index  hexutil.Uint `json:"txIndex"`
	Hash   common.Hash  `json:"txHash"`
	Result any          `json:"result"`
}

// Snapshot shares the completed prefix of the trace slice with a sealing
// task. The caller must treat that prefix and all call trees as read-only.
func (b *Block) Snapshot() Results {
	if b == nil {
		return Results{}
	}
	return b.Results
}

// Reorg lists removed hashes from old tip to ancestor and added hashes from
// ancestor to new tip. The common ancestor is excluded from both lists.
type Reorg struct {
	Ancestor common.Hash   `json:"ancestor"`
	Removed  []common.Hash `json:"removed"`
	Added    []common.Hash `json:"added"`
}

// Archive is shared by the importer and the miner. OnBlock and OnHead are
// called in commit order under the chain lock and must not perform file I/O.
type Archive interface {
	NewBlock() *Block
	OnBlock(block *types.Block, canonical bool, results Results, reorg *Reorg)
	OnHead(head *types.Block)
	Close() error
}
