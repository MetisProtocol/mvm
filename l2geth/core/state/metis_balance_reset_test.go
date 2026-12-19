package state

import (
	"math/big"
	"testing"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/MetisProtocol/mvm/l2geth/rollup/dump"
)

func newMetisBalanceResetState(t *testing.T, fork *big.Int) (*StateDB, *params.ChainConfig) {
	t.Helper()
	old := params.MetisMainnetBalanceResetBlock
	t.Cleanup(func() { params.MetisMainnetBalanceResetBlock = old })
	params.MetisMainnetBalanceResetBlock = fork
	s := newOVMPreimageState(t, true)
	s.SetCode(dump.OvmEthAddress, []byte{0x00})
	cfg := *params.AllCliqueProtocolChanges
	cfg.ChainID = params.MetisMainnetChainID
	return s, &cfg
}

func TestMetisBalanceReset(t *testing.T) {
	fork := big.NewInt(25_000_000)
	s, cfg := newMetisBalanceResetState(t, fork)
	if n := len(params.MetisBalanceResetAccounts()); n != 8 {
		t.Fatalf("reset covers %d accounts, want 8", n)
	}

	// Build the expected state independently. It includes an unrelated balance,
	// token metadata, and an account with a nonce, code and its own storage.
	token := dump.OvmEthAddress
	supplySlot := common.HexToHash("0x02")
	// At the audit block, the zero address held 761525588350020426 wei.
	zero := common.Address{}
	zeroAfter := big.NewInt(721_660_877_172_442_891)
	supplyAfter := new(big.Int).Add(zeroAfter, big.NewInt(123))
	s.SetState(token, common.HexToHash("0x03"), common.HexToHash("0xcafe"))
	s.SetState(token, supplySlot, common.BigToHash(supplyAfter))
	s.SetBalance(zero, zeroAfter)
	s.SetBalance(common.HexToAddress("0xabcd"), big.NewInt(123))
	holder := common.HexToAddress("0x3ef52903c94338aedb76731a33dcab77178b1108")
	s.SetNonce(holder, 4)
	s.SetCode(holder, []byte{0x00})
	s.SetState(holder, common.Hash{}, common.HexToHash("0x01"))
	wantRoot := s.IntermediateRoot(true)

	// The snapshot amounts have eight decimal places. Include an extra wei to
	// verify that the burn uses the exact balances at the fork.
	unit := big.NewInt(10_000_000_000)
	for address, amount := range map[string]int64{
		"0x3ef52903c94338aedb76731a33dcab77178b1108": 549_718_641_750,
		"0xe4caecc10a3a1f0c5526570ef05463624b61f8d0": 277_500_000_000,
		"0x9901c5616a16fe186be1d17593bc78c368421b24": 277_337_617_343,
		"0x7d6b35808ff1dd8ffbf67d549038d923ea8a9608": 277_000_000_000,
		"0x1fb4ac3991a0b55d0f4da1aaadb7935b1a68ed29": 9_900_000_000,
		"0x8e7c1e1f2e9e3dde473034d4cb0480987d3954da": 428_735_214,
		"0x13a752671ede4e85164d9935641644c24cf5d802": 199_874_294,
		"0xa61d8064fb2bbf74466a1d1b3caf791e8276079a": 1_428_284,
	} {
		s.SetBalance(common.HexToAddress(address), new(big.Int).Mul(big.NewInt(amount), unit))
	}
	s.AddBalance(holder, common.Big1)
	s.SetBalance(zero, big.NewInt(761_525_588_350_020_426))
	supply := new(big.Int).Mul(big.NewInt(1_392_086_296_885), unit)
	supply.Add(supply, common.Big1)
	supply.Add(supply, supplyAfter)
	s.SetState(token, supplySlot, common.BigToHash(supply))
	parentRoot := s.IntermediateRoot(true)

	for _, tc := range []struct {
		name                       string
		chainID, scheduled, number *big.Int
	}{
		{"disabled", params.MetisMainnetChainID, nil, fork},
		{"before", params.MetisMainnetChainID, fork, big.NewInt(24_999_999)},
		{"after", params.MetisMainnetChainID, fork, big.NewInt(25_000_001)},
		{"sepolia", params.MetisSepoliaChainID, fork, fork},
	} {
		cfg.ChainID = tc.chainID
		params.MetisMainnetBalanceResetBlock = tc.scheduled
		if err := s.ApplyMetisBalanceReset(cfg, tc.number); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := s.IntermediateRoot(true); got != parentRoot {
			t.Fatalf("%s: changed parent root to %s", tc.name, got)
		}
	}
	cfg.ChainID = params.MetisMainnetChainID
	params.MetisMainnetBalanceResetBlock = fork
	if err := s.ApplyMetisBalanceReset(cfg, fork); err != nil {
		t.Fatal(err)
	}
	if got := s.GetCommittedState(token, GetOVMBalanceKey(holder)); got != (common.Hash{}) {
		t.Fatalf("first transaction sees original balance %s", got.Big())
	}
	if got := s.GetCommittedState(token, GetOVMBalanceKey(zero)).Big(); got.Cmp(zeroAfter) != 0 {
		t.Fatalf("first transaction sees zero-address balance %s, want %s", got, zeroAfter)
	}
	if got := s.GetCommittedState(token, supplySlot).Big(); got.Cmp(supplyAfter) != 0 {
		t.Fatalf("first transaction sees total supply %s, want %s", got, supplyAfter)
	}
	if got := s.IntermediateRoot(true); got != wantRoot {
		t.Fatalf("post-fork root %s, want %s", got, wantRoot)
	}
}

func TestMetisBalanceResetCorrectionWithoutBurn(t *testing.T) {
	s, cfg := newMetisBalanceResetState(t, big.NewInt(1))
	// Reproduce the audited totals with the other holders aggregated into one.
	total, _ := new(big.Int).SetString("6473281893488982723656198", 10)
	supply, _ := new(big.Int).SetString("6473281853624271546078663", 10)
	slot := common.HexToHash("0x02")
	s.SetState(dump.OvmEthAddress, slot, common.BigToHash(supply))
	other := common.HexToAddress("0xabcd")
	s.SetBalance(other, supply)
	s.SetBalance(common.Address{}, new(big.Int).Sub(total, supply))
	s.Finalise(true)
	if err := s.ApplyMetisBalanceReset(cfg, big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	if s.GetBalance(common.Address{}).Sign() != 0 || s.GetBalance(other).Cmp(supply) != 0 {
		t.Fatal("zero-address debit did not reconcile balances to the audited supply")
	}
	if got := s.GetState(dump.OvmEthAddress, slot).Big(); got.Cmp(supply) != 0 {
		t.Fatalf("correction changed total supply from %s to %s", supply, got)
	}
}

func TestMetisBalanceResetRejectsInsufficientSupply(t *testing.T) {
	s, cfg := newMetisBalanceResetState(t, big.NewInt(1))
	s.SetBalance(common.Address{}, big.NewInt(params.MetisZeroAddressCorrectionWei))
	max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	s.SetState(dump.OvmEthAddress, common.HexToHash("0x02"), common.BigToHash(max))
	accounts := params.MetisBalanceResetAccounts()
	s.SetBalance(accounts[0], max)
	s.SetBalance(accounts[1], big.NewInt(1))
	before := s.IntermediateRoot(true)
	if err := s.ApplyMetisBalanceReset(cfg, big.NewInt(1)); err == nil {
		t.Fatal("accepted a burn larger than total supply")
	}
	if s.IntermediateRoot(true) != before {
		t.Fatal("failed burn changed state")
	}
}

func TestMetisBalanceResetRejectsInsufficientZeroBalance(t *testing.T) {
	s, cfg := newMetisBalanceResetState(t, big.NewInt(1))
	s.SetState(dump.OvmEthAddress, common.HexToHash("0x02"), common.BigToHash(big.NewInt(99)))
	s.SetBalance(params.MetisBalanceResetAccounts()[0], big.NewInt(99))
	s.SetBalance(common.Address{}, big.NewInt(params.MetisZeroAddressCorrectionWei-1))
	before := s.IntermediateRoot(true)
	if err := s.ApplyMetisBalanceReset(cfg, big.NewInt(1)); err == nil {
		t.Fatal("accepted a correction larger than the zero-address balance")
	}
	if s.IntermediateRoot(true) != before {
		t.Fatal("failed correction partially applied the burn")
	}
}
