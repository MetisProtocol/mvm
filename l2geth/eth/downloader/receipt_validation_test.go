package downloader

import (
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/core/types"
)

func TestFastSyncBlockValidation(t *testing.T) {
	result := func(height int64) *fetchResult {
		return &fetchResult{Header: &types.Header{Number: big.NewInt(height)}}
	}
	rejected := errors.New("enqueue lookup failed")
	// No chain is attached. Any receipt write before rejection fails the test.
	d := new(Downloader)
	var checked []uint64
	d.SetFastSyncBlockValidator(func(block *types.Block) error {
		checked = append(checked, block.NumberU64())
		if block.NumberU64() == 14_095_705 {
			return rejected
		}
		return nil
	})
	batch := []*fetchResult{result(14_095_704), result(14_095_705)}
	if err := d.commitFastSyncData(batch, new(stateSync)); err != rejected {
		t.Fatalf("batch error = %v, want %v", err, rejected)
	}
	if !slices.Equal(checked, []uint64{14_095_704, 14_095_705}) {
		t.Fatalf("unexpected batch checks %v", checked)
	}
	checked = nil
	if err := d.commitPivotBlock(batch[1]); err != rejected {
		t.Fatalf("pivot error = %v, want %v", err, rejected)
	}
	if !slices.Equal(checked, []uint64{14_095_705}) || d.committed != 0 {
		t.Fatalf("pivot checks %v, committed = %d", checked, d.committed)
	}
}
