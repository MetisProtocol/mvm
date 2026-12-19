package params

import "github.com/MetisProtocol/mvm/l2geth/common"

// MetisZeroAddressCorrectionWei is the excess of summed balances over
// totalSupply in the Andromeda audit at block 23,182,122. This debit only
// reduces balances. See the pinned audit report in the l2geth README.
const MetisZeroAddressCorrectionWei = 39_864_711_177_577_535

// MetisBalanceResetAccounts returns the fixed set of Andromeda accounts
// whose entire pre-fork METIS balances are removed.
func MetisBalanceResetAccounts() []common.Address {
	return []common.Address{
		common.HexToAddress("0x3ef52903c94338aedb76731a33dcab77178b1108"),
		common.HexToAddress("0xe4caecc10a3a1f0c5526570ef05463624b61f8d0"),
		common.HexToAddress("0x9901c5616a16fe186be1d17593bc78c368421b24"),
		common.HexToAddress("0x7d6b35808ff1dd8ffbf67d549038d923ea8a9608"),
		common.HexToAddress("0x1fb4ac3991a0b55d0f4da1aaadb7935b1a68ed29"),
		common.HexToAddress("0x8e7c1e1f2e9e3dde473034d4cb0480987d3954da"),
		common.HexToAddress("0x13a752671ede4e85164d9935641644c24cf5d802"),
		common.HexToAddress("0xa61d8064fb2bbf74466a1d1b3caf791e8276079a"),
	}
}
