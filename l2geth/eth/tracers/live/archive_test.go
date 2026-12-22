package live

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/consensus/ethash"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/rawdb"
	"github.com/MetisProtocol/mvm/l2geth/core/tracing"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/core/vm"
	"github.com/MetisProtocol/mvm/l2geth/eth/tracers/native"
	"github.com/MetisProtocol/mvm/l2geth/params"
)

func rows(t *testing.T, dir string) []record {
	t.Helper()
	var result []record
	files, err := filepath.Glob(filepath.Join(dir, "trace-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		scan := bufio.NewScanner(f)
		for scan.Scan() {
			var row record
			if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
				t.Fatal(err)
			}
			result = append(result, row)
		}
		if err = scan.Err(); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	return result
}

func TestLiveTraceReorgAndRestart(t *testing.T) {
	db, err := rawdb.NewDatabaseWithFreezer(rawdb.NewMemoryDatabase(), t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := params.AllEthashProtocolChanges
	genesis := (&core.Genesis{Config: cfg}).MustCommit(db)
	engine := ethash.NewFaker()
	open := func() *core.BlockChain {
		chain, err := core.NewBlockChain(db, nil, cfg, engine, vm.Config{}, func(b *types.Block) bool { return b.Coinbase()[0] == 1 })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(chain.Stop)
		return chain
	}
	branch := func(id byte, n int) types.Blocks {
		blocks, _ := core.GenerateChain(cfg, genesis, engine, db, n, func(_ int, b *core.BlockGen) { b.SetCoinbase(common.Address{id}) })
		return blocks
	}
	dir := t.TempDir()
	options := fmt.Sprintf(`{"path":%q}`, dir)
	chain := open()
	if err := Attach(chain, "callTracer", options); err != nil {
		t.Fatal(err)
	}
	main, fork := branch(1, 2), branch(2, 3)
	for _, blocks := range []types.Blocks{main, fork} {
		if _, err := chain.InsertChain(blocks); err != nil {
			t.Fatal(err)
		}
	}
	if err := chain.SetHead(1); err != nil {
		t.Fatal(err)
	}
	chain.Stop()
	got := rows(t, dir)
	if len(got) != 6 || *got[2].Canonical || *got[3].Canonical || !*got[4].Canonical {
		t.Fatalf("unexpected branch records: %+v", got)
	}
	change := got[4].Reorg
	if change == nil || change.Ancestor != genesis.Hash() ||
		!slices.Equal(change.Removed, []common.Hash{main[1].Hash(), main[0].Hash()}) ||
		!slices.Equal(change.Added, []common.Hash{fork[0].Hash(), fork[1].Hash(), fork[2].Hash()}) {
		t.Fatalf("missing promoted side chain: %+v", change)
	}
	if got[5].Kind != "rewind" || got[5].Hash != fork[0].Hash() || got[5].Previous.Hash != fork[2].Hash() {
		t.Fatalf("bad rewind: %+v", got[5])
	}
	// Simulate the node advancing while tracing is disabled.
	chain = open()
	if _, err := chain.InsertChain(fork[1:]); err != nil {
		t.Fatal(err)
	}
	chain.Stop()
	chain = open()
	if err := Attach(chain, "callTracer", options); err != nil {
		t.Fatal(err)
	}
	chain.Rollback([]common.Hash{fork[2].Hash()})
	chain.Stop()
	got = rows(t, dir)
	if len(got) != 8 || got[6].Kind != "gap" || got[6].Hash != fork[2].Hash() || got[6].Previous.Hash != fork[0].Hash() {
		t.Fatalf("missing gap: %+v", got)
	}
	if got[7].Kind != "rewind" || got[7].Hash != fork[1].Hash() || got[7].Previous.Hash != fork[2].Hash() {
		t.Fatalf("missing rollback: %+v", got[7])
	}
}

func TestLiveTraceLateSeal(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	cfg := params.AllEthashProtocolChanges
	genesis := (&core.Genesis{Config: cfg}).MustCommit(db)
	engine := ethash.NewFaker()
	defer engine.Close()
	chain, err := core.NewBlockChain(db, nil, cfg, engine, vm.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	dir := t.TempDir()
	if err := Attach(chain, "callTracer", fmt.Sprintf(`{"path":%q}`, dir)); err != nil {
		t.Fatal(err)
	}
	blocks, _ := core.GenerateChain(cfg, genesis, engine, db, 1, nil)
	state, err := chain.StateAt(blocks[0].Root())
	if err != nil {
		t.Fatal(err)
	}
	trace := chain.NewBlockTrace()
	chain.Stop()
	if _, err := chain.WriteBlockWithTrace(blocks[0], nil, nil, state, true, trace.Snapshot()); err == nil {
		t.Fatal("accepted late seal after archive shutdown")
	}
	if chain.CurrentBlock().Hash() != genesis.Hash() || len(rows(t, dir)) != 0 {
		t.Fatal("late seal changed the chain or archive")
	}
}

func TestLiveTraceSegments(t *testing.T) {
	dir := t.TempDir()
	// The previous writer died during the very first manifest write.
	if err := os.WriteFile(filepath.Join(dir, "manifest.json.tmp"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	info := manifest{Version: 1, ChainID: "1088", Genesis: common.Hash{1}}
	files, err := openFiles(dir, 1, info)
	if err != nil {
		t.Fatal(err)
	}
	if dup, err := openFiles(dir, 1, info); err == nil {
		dup.close()
		t.Fatal("two active writers")
	}
	// A rotation checkpoints the completed first segment. Simulate a crash
	// after a complete row and a partial row in the second segment.
	for n := uint64(1); n <= 2; n++ {
		if err = files.append(record{Kind: "gap", Position: Position{n, common.Hash{byte(n)}}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = files.file.WriteString(`{"kind":"block"`); err != nil {
		t.Fatal(err)
	}
	if err = files.close(); err != nil {
		t.Fatal(err)
	}
	incompatible := info
	incompatible.Tracer.WithLog = true
	if f, err := openFiles(dir, 1, incompatible); err == nil {
		f.close()
		t.Fatal("accepted incompatible configuration")
	}
	files, err = openFiles(dir, 1024, info)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := files.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if files.Segment != 2 || files.Head.Number != 2 || files.Offset != stat.Size() || len(rows(t, dir)) != 2 {
		t.Fatalf("bad recovery: %+v", files.checkpoint)
	}
	if err := files.close(); err != nil {
		t.Fatal(err)
	}
	// An operator moved the closed segment and lost the checkpoint.
	// Reinitializing would reuse its number and orphan the active segment.
	for _, name := range []string{"trace-000001.jsonl", "checkpoint.json"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if f, err := openFiles(dir, 1024, info); err == nil {
		f.close()
		t.Fatal("reused a segment number after loss of the checkpoint")
	}
}

func TestLiveTraceQueueFull(t *testing.T) {
	dir := t.TempDir()
	files, err := openFiles(dir, 1024, manifest{Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Hold off the writer until the single queue slot is occupied.
	a := &archive{queue: make(chan record, 1), done: make(chan struct{}), limit: 1024}
	for n := int64(1); n <= 3; n++ {
		b := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(n)})
		a.OnBlock(b, true, tracing.Results{}, nil)
	}
	go a.run(files)
	if err := a.Close(); err == nil {
		t.Fatal("missing overflow error")
	}
	got := rows(t, dir)
	if len(got) != 2 || got[0].Kind != "block" || got[0].Number != 1 ||
		got[1].Kind != "pause" || got[1].Number != 2 || got[1].Previous.Hash != got[0].Hash {
		t.Fatalf("expected a drain followed by the first missed position: %+v", got)
	}
}

func TestLiveTraceWriteError(t *testing.T) {
	dir := t.TempDir()
	files, err := openFiles(dir, 1024, manifest{Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Force an actual write error without requiring a full filesystem.
	files.file.Close()
	files.file, err = os.Open(files.filename())
	if err != nil {
		t.Fatal(err)
	}
	a := newArchive(files, native.CallConfig{}, 1024)
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)})
	a.OnBlock(block, true, tracing.Results{}, nil)
	if err := a.Close(); err == nil || len(rows(t, dir)) != 0 {
		t.Fatalf("write failure went unreported: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "checkpoint.json"))
	var saved checkpoint
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Offset != 0 || saved.Head.Number != 0 {
		t.Fatalf("checkpoint advanced on error: %s, %v", data, err)
	}
}

func TestLiveTraceOversizeContinuesImport(t *testing.T) {
	cfg := params.AllEthashProtocolChanges
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	// A valid contract returning 1 MiB exceeds a 1 MiB trace budget once
	// the frame itself is included.
	contract := common.Address{2}
	spec := core.Genesis{Config: cfg, GasLimit: 10_000_000, Alloc: core.GenesisAlloc{
		contract: {Balance: new(big.Int), Code: common.FromHex("621000006000f3")},
	}}
	genesis := spec.MustCommit(db)
	engine := ethash.NewFaker()
	chain, err := core.NewBlockChain(db, nil, cfg, engine, vm.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	dir := t.TempDir()
	if err = Attach(chain, "callTracer", fmt.Sprintf(`{"path":%q,"queueSize":1}`, dir)); err != nil {
		t.Fatal(err)
	}
	blocks, _ := core.GenerateChain(cfg, genesis, engine, db, 2, func(i int, b *core.BlockGen) {
		if i == 0 {
			sender := common.Address{1}
			tx := types.NewTransaction(0, contract, new(big.Int), 4_000_000, new(big.Int), nil)
			tx.SetTransactionMeta(types.NewTransactionMeta(big.NewInt(1), 10, &sender, types.QueueOriginL1ToL2, nil, nil, nil))
			b.AddTx(tx)
		}
	})
	if _, err = chain.InsertChain(blocks); err != nil {
		t.Fatal(err)
	}
	if chain.CurrentBlock().Hash() != blocks[1].Hash() {
		t.Fatal("trace failure interrupted import")
	}
	if err := chain.StopAndFlushTraces(); err == nil {
		t.Fatal("importer was not notified of the incomplete archive")
	}
	got := rows(t, dir)
	if len(got) != 1 || got[0].Kind != "pause" || got[0].Hash != blocks[0].Hash() || got[0].Reason == "" {
		t.Fatalf("missing first dropped position: %+v", got)
	}
}

func TestLiveTraceConfig(t *testing.T) {
	for _, opts := range []string{"", `{}`, `{"path":"x","logs":true}`, `{"path":"x"}{}`, `{"queueSize":-1}`} {
		if err := Attach(nil, "callTracer", opts); err == nil {
			t.Errorf("accepted %q", opts)
		}
	}
	if err := Attach(nil, "callTracerLegacy", "{}"); err == nil {
		t.Fatal("accepted JS tracer")
	}
	if err := Attach(nil, "", ""); err != nil {
		t.Fatal(err)
	}
}
