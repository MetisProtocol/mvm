// Package live archives completed MVM call traces in block commit order.
package live

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/tracing"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/eth/tracers/native"
	"github.com/MetisProtocol/mvm/l2geth/log"
)

type config struct {
	native.CallConfig
	Path      string `json:"path"`
	MaxSize   uint32 `json:"maxSize"`   // segment size in MiB
	QueueSize uint32 `json:"queueSize"` // retained data in MiB
}

// Attach is called before starting any chain writers.
func Attach(chain *core.BlockChain, name, options string) error {
	if name == "" && options == "" {
		return nil
	}
	if name != "callTracer" {
		return fmt.Errorf("unsupported --vmtrace %q (expected callTracer)", name)
	}
	var cfg config
	decoder := json.NewDecoder(strings.NewReader(options))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return fmt.Errorf("invalid --vmtrace.jsonconfig: %w", err)
	}
	if !json.Valid([]byte(options)) || strings.TrimSpace(cfg.Path) == "" {
		return errors.New("--vmtrace.jsonconfig must be a single JSON object with a nonempty path")
	}
	if cfg.MaxSize == 0 {
		cfg.MaxSize = 100
	}
	if cfg.QueueSize == 0 {
		cfg.QueueSize = 64
	}
	head := position(chain.CurrentBlock())
	info := manifest{
		Version: 1,
		ChainID: chain.Config().ChainID.String(),
		Genesis: chain.Genesis().Hash(),
		Tracer:  cfg.CallConfig,
		Base:    head,
	}
	files, err := openFiles(cfg.Path, int64(cfg.MaxSize)<<20, info)
	if err != nil {
		return fmt.Errorf("cannot open trace archive: %w", err)
	}
	if files.Head != head {
		log.Warn("Trace archive head differs from chain, recording gap", "archive", files.Head, "canonicalHash", chain.GetCanonicalHash(files.Head.Number), "head", head)
		if err := files.append(record{Kind: "gap", Position: head}); err != nil {
			files.close()
			return err
		}
	}
	a := newArchive(files, cfg.CallConfig, uint64(cfg.QueueSize)<<20)
	chain.SetTraceArchive(a)
	log.Info("Live call tracing enabled", "path", cfg.Path, "head", head.Number, "hash", head.Hash, "queueMiB", cfg.QueueSize)
	return nil
}

// Position identifies a block even if its height is later reused.
type Position struct {
	Number uint64      `json:"blockNumber"`
	Hash   common.Hash `json:"blockHash"`
}

func position(block *types.Block) Position {
	return Position{block.NumberU64(), block.Hash()}
}

type record struct {
	Kind string `json:"kind"`
	Position
	Parent    *common.Hash        `json:"parentHash,omitempty"`
	Canonical *bool               `json:"canonical,omitempty"`
	Traces    *[]tracing.TxResult `json:"traces,omitempty"`
	Reorg     *tracing.Reorg      `json:"reorg,omitempty"`
	Previous  *Position           `json:"previous,omitempty"`
	Reason    string              `json:"reason,omitempty"`
	size      uint64
}

type archive struct {
	config native.CallConfig
	limit  uint64
	queue  chan record
	done   chan struct{}

	// Protect accounting and shutdown only. The writer never holds mu during IO.
	mu      sync.Mutex
	queued  uint64
	closed  bool
	missing *record
	err     error
}

func newArchive(files *segments, cfg native.CallConfig, limit uint64) *archive {
	a := &archive{config: cfg, limit: limit, queue: make(chan record, 4096), done: make(chan struct{})}
	go a.run(files)
	return a
}

func (a *archive) NewBlock() *tracing.Block {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	return native.NewBlock(a.config, a.limit)
}

func (a *archive) OnBlock(block *types.Block, canonical bool, results tracing.Results, change *tracing.Reorg) {
	if results.Err == nil && len(block.Transactions()) != len(results.Traces) {
		results.Err = fmt.Errorf("expected %d transaction traces, got %d", len(block.Transactions()), len(results.Traces))
	}
	if results.Traces == nil {
		results.Traces = []tracing.TxResult{}
	}
	if change != nil {
		results.Bytes += uint64(len(change.Removed)+len(change.Added)) * common.HashLength
	}
	parent := block.ParentHash()
	a.submit(record{
		Kind:      "block",
		Position:  position(block),
		Parent:    &parent,
		Canonical: &canonical,
		Traces:    &results.Traces,
		Reorg:     change,
		size:      results.Bytes,
	}, results.Err)
}

func (a *archive) OnHead(block *types.Block) {
	a.submit(record{Kind: "head", Position: position(block)}, nil)
}

func (a *archive) submit(r record, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	if err == nil && r.size <= a.limit-a.queued {
		select {
		case a.queue <- r:
			a.queued += r.size
			return
		default:
		}
	}
	if err == nil {
		err = errors.New("trace write queue full")
	}
	// Stop accepting blocks, drain earlier rows and persist the first
	// missed position if the disk is still writable.
	a.missing = &record{Kind: "pause", Position: r.Position, Reason: err.Error()}
	a.err = fmt.Errorf("trace archive paused at block %d (%s): %w", r.Number, r.Hash, err)
	a.closeQueue()
	// A blocked log destination must not stall the chain while the queue
	// is full. There is at most one pause per archive.
	go log.Error("Live trace archive paused until restart", "err", a.err)
}

// closeQueue is called with mu held. Closing the queue publishes missing to
// the writer, which only reads it after receiving the end of the stream.
func (a *archive) closeQueue() {
	if !a.closed {
		a.closed = true
		close(a.queue)
	}
}

func (a *archive) run(files *segments) {
	defer close(a.done)
	err := a.write(files)
	if err != nil {
		a.mu.Lock()
		a.closeQueue()
		a.mu.Unlock()
		log.Error("Live trace archive write failed, paused until restart", "err", err)
		for range a.queue {
		} // Release pending call trees after a disk failure.
	}
	closeErr := files.close()
	a.mu.Lock()
	a.err = errors.Join(a.err, err, closeErr)
	a.mu.Unlock()
}

func (a *archive) write(files *segments) error {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case r, ok := <-a.queue:
			if !ok {
				if a.missing != nil {
					if err := files.append(*a.missing); err != nil {
						return err
					}
				}
				return files.flush()
			}
			if err := files.append(r); err != nil {
				return fmt.Errorf("block %d (%s): %w", r.Number, r.Hash, err)
			}
			a.mu.Lock()
			a.queued -= r.size
			a.mu.Unlock()
		case <-ticker.C:
			if err := files.flush(); err != nil {
				return fmt.Errorf("sync through block %d (%s): %w", files.Head.Number, files.Head.Hash, err)
			}
		}
	}
}

func (a *archive) Close() error {
	a.mu.Lock()
	a.closeQueue()
	a.mu.Unlock()
	<-a.done
	return a.err
}
