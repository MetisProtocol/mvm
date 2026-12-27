// SPDX-License-Identifier: MIT
pragma solidity ^0.8.9;

/// @notice Admission rule for L2 calls using the Istanbul calldata schedule.
library Lib_EnqueueGas {
    uint256 internal constant ANDROMEDA_CHAIN_ID = 1088;
    uint256 internal constant ANDROMEDA_MAX_GAS = 5_000_000;

    // Reserve a small execution allowance above worst-case intrinsic gas.
    // Relayers must still budget for the destination call itself.
    uint256 internal constant EXECUTION_RESERVE = 5_000;

    function check(
        uint256 _chainId,
        uint256 _encodedLength,
        uint256 _gasLimit
    ) internal pure {
        // Check the gas requested for this enqueue, including a replay's new limit.
        // Never rewrite the original gas limit used to authenticate an earlier message.
        if (_chainId == ANDROMEDA_CHAIN_ID) {
            require(_gasLimit <= ANDROMEDA_MAX_GAS, "L2 gas exceeds Andromeda message cap.");
        }
        // Charge every byte of the final relay envelope at the nonzero rate.
        // The queue enforces its own flat minimum and maximum independently.
        require(
            _gasLimit >= 21_000 + 16 * _encodedLength + EXECUTION_RESERVE,
            "Insufficient L2 gas for encoded message."
        );
    }
}
