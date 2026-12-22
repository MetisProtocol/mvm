// Copyright 2021 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

// Package native implements frame tracing adapted from go-ethereum v1.17.5.
package native

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strings"
	"sync/atomic"

	"github.com/MetisProtocol/mvm/l2geth/accounts/abi"
	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/common/hexutil"
	"github.com/MetisProtocol/mvm/l2geth/core/tracing"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/core/vm"
)

// CallConfig selects call depth and log collection for RPC and live traces.
type CallConfig struct {
	OnlyTopCall bool `json:"onlyTopCall"`
	WithLog     bool `json:"withLog"`
}

type callLog struct {
	Address  common.Address `json:"address"`
	Topics   []common.Hash  `json:"topics"`
	Data     hexutil.Bytes  `json:"data"`
	Index    hexutil.Uint   `json:"index"`
	Position hexutil.Uint   `json:"position"`
}

type callFrame struct {
	From         common.Address  `json:"from"`
	Gas          hexutil.Uint64  `json:"gas"`
	GasUsed      hexutil.Uint64  `json:"gasUsed"`
	To           *common.Address `json:"to,omitempty"`
	Input        hexutil.Bytes   `json:"input"`
	Output       hexutil.Bytes   `json:"output,omitempty"`
	Error        string          `json:"error,omitempty"`
	RevertReason string          `json:"revertReason,omitempty"`
	Calls        []*callFrame    `json:"calls,omitempty"`
	Logs         []callLog       `json:"logs,omitempty"`
	Value        *hexutil.Big    `json:"value,omitempty"`
	Type         string          `json:"type"`
}

// CallTracer builds a tree of nested EVM calls for one execution at a time.
type CallTracer struct {
	config   CallConfig
	stack    []*callFrame
	depth    int
	gasLimit uint64
	stop     atomic.Pointer[error]
	// Charge retained bytes, including approximate frame and log overhead,
	// before copying VM memory. RPC tracing has no block limit.
	limit, used uint64
}

// NewCallTracer creates a tracer for an RPC request.
func NewCallTracer(config CallConfig) *CallTracer {
	return &CallTracer{config: config, limit: math.MaxUint64}
}

// Hooks returns the callbacks to install on the executing EVM.
func (t *CallTracer) Hooks() *tracing.Hooks {
	h := &tracing.Hooks{
		OnTxStart: t.onTxStart, OnTxEnd: t.onTxEnd,
		OnEnter: t.onEnter, OnExit: t.onExit,
	}
	if t.config.WithLog {
		h.OnLog = t.onLog
	}
	return h
}

// NewBlock collects completed roots in execution order. No EVM, transaction
// or receipt objects are retained by the background writer.
func NewBlock(config CallConfig, limit uint64) *tracing.Block {
	t := NewCallTracer(config)
	t.limit = limit
	block := &tracing.Block{Hooks: t.Hooks()}
	block.Hooks.OnTxEnd = func(receipt *types.Receipt, err error) {
		if err != nil || block.Err != nil {
			return // A miner can discard an invalid tx and try the next one.
		}
		t.onTxEnd(receipt, nil)
		frame, err := t.result()
		if err != nil {
			block.Err = err
			return
		}
		block.Traces = append(block.Traces, tracing.TxResult{
			Index:  hexutil.Uint(receipt.TransactionIndex),
			Hash:   receipt.TxHash,
			Result: frame,
		})
		block.Bytes += t.used
		t.limit -= t.used
	}
	return block
}

func (t *CallTracer) onTxStart(gasLimit uint64) {
	t.gasLimit = gasLimit
	t.used = 0
	t.stack = t.stack[:0]
}

func (t *CallTracer) reserve(n uint64) bool {
	if t.stop.Load() != nil {
		return false
	}
	if n > t.limit-t.used {
		t.Stop(errors.New("call trace exceeds block memory budget"))
		return false
	}
	t.used += n
	return true
}

func (t *CallTracer) onEnter(depth int, op byte, from, to common.Address, input []byte, gas uint64, value *big.Int) {
	t.depth = depth
	if t.config.OnlyTopCall && depth > 0 || !t.reserve(512+uint64(len(input))) {
		return
	}
	if depth == 0 {
		gas = t.gasLimit
	}
	f := &callFrame{
		Type:  vm.OpCode(op).String(),
		From:  from,
		To:    &to,
		Input: bytes.Clone(input),
		Gas:   hexutil.Uint64(gas),
	}
	// MVM's opcode implementation returns value to a mutable big.Int pool.
	if value != nil {
		f.Value = (*hexutil.Big)(new(big.Int).Set(value))
	}
	t.stack = append(t.stack, f)
}

func (t *CallTracer) onExit(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
	t.depth = depth - 1
	if t.config.OnlyTopCall && depth > 0 || !t.reserve(uint64(len(output))) {
		return
	}
	f := t.stack[depth]
	f.GasUsed = hexutil.Uint64(gasUsed)
	if !reverted {
		f.Output = bytes.Clone(output)
	} else {
		f.Error = strings.TrimPrefix(err.Error(), "evm: ")
		// The legacy MVM opcode table lacks the name of the INVALID instruction.
		if err == vm.ErrInvalidOpCode(0xfe) {
			f.Error = "invalid opcode: INVALID"
		}
		if f.Type == "CREATE" || f.Type == "CREATE2" {
			f.To = nil
		}
		if errors.Is(err, vm.ErrExecutionReverted) && len(output) != 0 {
			f.Output = bytes.Clone(output)
			if reason, err := abi.UnpackRevert(f.Output); err == nil && t.reserve(uint64(len(reason))) {
				f.RevertReason = reason
			}
		}
	}
	if depth > 0 {
		t.stack[depth] = nil
		t.stack = t.stack[:depth]
		parent := t.stack[depth-1]
		parent.Calls = append(parent.Calls, f)
	}
}

func (t *CallTracer) onLog(event *types.Log) {
	if t.config.OnlyTopCall && t.depth > 0 || !t.reserve(128+uint64(len(event.Data))+32*uint64(len(event.Topics))) {
		return
	}
	f := t.stack[t.depth]
	f.Logs = append(f.Logs, callLog{
		Address:  event.Address,
		Topics:   append([]common.Hash{}, event.Topics...),
		Data:     bytes.Clone(event.Data),
		Index:    hexutil.Uint(event.Index),
		Position: hexutil.Uint(len(f.Calls)),
	})
}

func (t *CallTracer) onTxEnd(receipt *types.Receipt, err error) {
	if err != nil || t.stop.Load() != nil || len(t.stack) != 1 {
		return
	}
	t.stack[0].GasUsed = hexutil.Uint64(receipt.GasUsed)
	if t.config.WithLog {
		clearFailedLogs(t.stack[0], false)
	}
}

func clearFailedLogs(f *callFrame, failed bool) {
	failed = failed || f.Error != ""
	if failed {
		f.Logs = nil
	}
	for _, child := range f.Calls {
		clearFailedLogs(child, failed)
	}
}

func (t *CallTracer) result() (*callFrame, error) {
	if reason := t.stop.Load(); reason != nil {
		return nil, *reason
	}
	if len(t.stack) != 1 {
		return nil, errors.New("incomplete call trace")
	}
	return t.stack[0], nil
}

// GetResult encodes the completed root, unless tracing was interrupted.
func (t *CallTracer) GetResult() (json.RawMessage, error) {
	f, err := t.result()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(f)
	if reason := t.stop.Load(); reason != nil {
		return nil, *reason
	}
	return data, err
}

// Stop can run concurrently with execution or encoding. The first reason wins.
func (t *CallTracer) Stop(err error) {
	if err == nil {
		err = errors.New("tracing stopped")
	}
	t.stop.CompareAndSwap(nil, &err)
}
