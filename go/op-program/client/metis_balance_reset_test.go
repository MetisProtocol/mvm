package client

import (
	"math/big"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/core"
	"github.com/MetisProtocol/mvm/l2geth/core/rawdb"
	"github.com/MetisProtocol/mvm/l2geth/core/state"
	"github.com/MetisProtocol/mvm/l2geth/core/types"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/MetisProtocol/mvm/l2geth/rollup"
	"github.com/MetisProtocol/mvm/l2geth/rollup/dump"
	"github.com/ethereum-optimism/optimism/go/op-program/chainconfig"
	l2test "github.com/ethereum-optimism/optimism/go/op-program/client/l2/test"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"
	"github.com/stretchr/testify/require"
)

type balanceResetOracle struct {
	*l2test.KvStateOracle
	parent *types.Block
	safe   *rollup.BatchHeader
}

func (o balanceResetOracle) BlockByHash(common.Hash) *types.Block                   { return o.parent }
func (o balanceResetOracle) StateBatchHeaderByHash(common.Hash) *rollup.BatchHeader { return o.safe }
func (o balanceResetOracle) StateBatchesByHash(common.Hash) []common.Hash {
	return []common.Hash{o.parent.Root()}
}

func TestMetisBalanceResetDerivation(t *testing.T) {
	old := params.MetisMainnetBalanceResetBlock
	t.Cleanup(func() { params.MetisMainnetBalanceResetBlock = old })
	params.MetisMainnetBalanceResetBlock = big.NewInt(25_000_000)
	cfg := chainconfig.MetisAndromedaChainConfig
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	target := params.MetisBalanceResetAccounts()[0]
	supplySlot := common.HexToHash("0x02")
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	parent := (&core.Genesis{
		Number: 24_999_999, Config: cfg,
		Alloc: core.GenesisAlloc{
			common.Address{}: {Balance: big.NewInt(params.MetisZeroAddressCorrectionWei)},
			sender:           {Balance: big.NewInt(100_000)},
			target:           {Balance: big.NewInt(99)},
			dump.OvmEthAddress: {Balance: new(big.Int), Code: []byte{0x00}, Storage: map[common.Hash]common.Hash{
				supplySlot: common.BigToHash(big.NewInt(100_099)),
			}},
		},
	}).ToBlock(db)
	extra, err := rollup.NewExtraData(1, common.Address{}, parent.Hash(), parent.Number())
	require.NoError(t, err)
	safe := &rollup.BatchHeader{BatchRoot: parent.Root(), BatchSize: big.NewInt(1), PrevTotalElements: big.NewInt(24_999_998), ExtraData: extra}
	oracle := balanceResetOracle{l2test.NewKvStateOracle(t, db), parent, safe}

	// The first transaction credits the cleared account and pays the fee vault.
	tx := types.NewTransaction(0, target, big.NewInt(7), params.TxGas, big.NewInt(1), nil)
	tx.SetIndex(parent.NumberU64())
	tx.SetL1BlockNumber(1)
	tx.SetL1Timestamp(10)
	tx, err = types.SignTx(tx, types.NewEIP155Signer(cfg.ChainID), key)
	require.NoError(t, err)
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(25_000_000), Time: 10}).WithBody([]*types.Transaction{tx}, nil)
	disputed := &rollup.BatchHeader{BatchSize: big.NewInt(1), PrevTotalElements: parent.Number()}
	roots, err := deriveL2States(log.New(), oracle, nil, oracle, cfg, safe.Hash(), []*types.Block{block}, safe, disputed)
	require.NoError(t, err)
	require.Len(t, roots, 1)

	want, err := state.New(parent.Root(), state.NewDatabase(db))
	require.NoError(t, err)
	want.SetBalance(common.Address{}, new(big.Int))
	want.SetBalance(target, big.NewInt(7))
	want.SetBalance(sender, big.NewInt(100_000-21_000-7))
	want.SetNonce(sender, 1)
	want.SetBalance(dump.OvmFeeWallet, big.NewInt(21_000))
	want.SetState(dump.OvmEthAddress, supplySlot, common.BigToHash(big.NewInt(100_000)))
	require.Equal(t, want.IntermediateRoot(true), common.BytesToHash(roots[0]))
}
