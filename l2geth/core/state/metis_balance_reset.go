package state

import (
	"fmt"
	"math/big"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/params"
	"github.com/MetisProtocol/mvm/l2geth/rollup/dump"
	"github.com/MetisProtocol/mvm/l2geth/rollup/rcfg"
)

// ApplyMetisBalanceReset runs once on the parent state, before any transactions
// in the fork block. Transfers to these accounts remain valid from then on.
func (s *StateDB) ApplyMetisBalanceReset(config *params.ChainConfig, number *big.Int) error {
	fork := config.MetisBalanceResetBlock()
	if fork == nil || fork.Cmp(number) != 0 || !rcfg.UsingOVM {
		return nil
	}

	// MVM_Coinbase stores _balances at mapping slot 0 (GetBalance/SetBalance)
	// and _totalSupply at slot 2. Check all reads and the full sum before writing.
	accounts := params.MetisBalanceResetAccounts()
	burn := new(big.Int)
	for _, addr := range accounts {
		burn.Add(burn, s.GetBalance(addr))
	}
	zero := common.Address{}
	zeroBalance := s.GetBalance(zero)
	correction := big.NewInt(params.MetisZeroAddressCorrectionWei)
	supplySlot := common.BigToHash(big.NewInt(2))
	supply := s.GetState(dump.OvmEthAddress, supplySlot).Big()
	if err := s.Error(); err != nil {
		return err
	}
	if token := s.getStateObject(dump.OvmEthAddress); token != nil && token.dbErr != nil {
		return token.dbErr
	}
	if supply.Cmp(burn) < 0 {
		return fmt.Errorf("METIS balance reset: burn %s exceeds total supply %s", burn, supply)
	}
	if zeroBalance.Cmp(correction) < 0 {
		return fmt.Errorf("METIS balance reset: correction %s exceeds zero-address balance %s", correction, zeroBalance)
	}

	// The historical gas shortfall increased balances without increasing
	// totalSupply. Correct it even if all eight burn accounts are empty.
	s.SubBalance(zero, correction)
	if burn.Sign() != 0 {
		for _, addr := range accounts {
			s.SetBalance(addr, common.Big0)
		}
		s.SetState(dump.OvmEthAddress, supplySlot, common.BigToHash(supply.Sub(supply, burn)))
	}

	// The first transaction must see the post-fork values as original storage
	// for SSTORE gas accounting, even if it writes one of the same slots.
	s.Finalise(config.IsEIP158(number))
	return nil
}
