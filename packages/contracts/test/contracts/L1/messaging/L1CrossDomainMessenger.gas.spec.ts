import { strict as assert } from 'assert'
import { ethers } from 'hardhat'

describe('L1CrossDomainMessenger gas limits', () => {
  const andromeda = 1088
  const cap = 5_000_000
  const aboveCap = /L2 gas exceeds Andromeda message cap/
  const belowMinimum = /Insufficient L2 gas for encoded message/

  async function fixture() {
    const [sender, recipient] = await ethers.getSigners()
    const Manager = await ethers.getContractFactory('Lib_AddressManager')
    const manager = await Manager.deploy()
    const Queue = await ethers.getContractFactory('CanonicalTransactionChain')
    const queue = await Queue.deploy(manager.address, 8_000_000, 32, 60_000)
    const Oracle = await ethers.getContractFactory('MVM_DiscountOracle')
    const oracle = await Oracle.deploy(manager.address, 1)
    const Messenger = await ethers.getContractFactory('L1CrossDomainMessenger')
    const implementation = await Messenger.deploy()
    const Proxy = await ethers.getContractFactory('Lib_ResolvedDelegateProxy')
    const name = 'OVM_L1CrossDomainMessenger'
    const proxy = await Proxy.deploy(manager.address, name)
    const messenger = implementation.attach(proxy.address)

    await manager.setAddress(name, implementation.address)
    await manager.setAddress('Proxy__OVM_L1CrossDomainMessenger', proxy.address)
    await manager.setAddress('CanonicalTransactionChain', queue.address)
    await manager.setAddress('MVM_DiscountOracle', oracle.address)
    await manager.setAddress('METIS_MANAGER', sender.address)
    await oracle.setWhitelistedXDomainSender(sender.address, true)
    await messenger.initialize(manager.address)
    return {
      messenger,
      queue,
      oracle,
      sender: sender.address,
      target: recipient.address,
    }
  }

  it('uses the full ABI-encoded relay including padding for the minimum', async () => {
    const { messenger, queue, sender, target } = await fixture()
    const relay = await ethers.getContractAt('IL2CrossDomainMessenger', target)
    const message = new Uint8Array(4609)
    const encoded = relay.interface.encodeFunctionData('relayMessage', [
      target,
      sender,
      message,
      0,
    ])
    const minimum = 21_000 + 16 * ethers.utils.hexDataLength(encoded) + 5_000
    assert(minimum > 100_000)

    await assert.rejects(
      messenger.sendMessage(target, message, minimum - 1),
      belowMinimum
    )
    await messenger.sendMessage(target, message, minimum)
    assert.equal(await queue.getQueueLength(), 1)
    await assert.rejects(
      messenger.replayMessage(target, sender, message, 0, minimum, minimum - 1),
      belowMinimum
    )
    await messenger.replayMessage(target, sender, message, 0, minimum, minimum)
    assert.equal(await queue.getQueueLength(), 2)
  })

  it('accepts the Andromeda cap and rolls back the fee on rejection', async () => {
    const { messenger, queue, oracle, target } = await fixture()
    await messenger.sendMessageViaChainId(andromeda, target, '0x', cap, {
      value: 1,
    })
    await assert.rejects(
      messenger.sendMessage(target, '0x', cap + 1, { value: 2 }),
      aboveCap
    )
    await assert.rejects(
      messenger.sendMessageViaChainId(andromeda, target, '0x', cap + 1),
      aboveCap
    )
    assert.equal(await queue.getQueueLength(), 1)
    assert((await oracle.l2ChainSeqGas(andromeda)).eq(1))
  })

  it('authenticates the original gas limit and bounds the replay limit', async () => {
    const { messenger, queue, sender, target } = await fixture()
    const original = 200_000
    await messenger.sendMessage(target, '0x', original)
    await assert.rejects(
      messenger.replayMessage(target, sender, '0x', 0, original + 1, cap),
      /Provided message has not been enqueued/
    )
    await assert.rejects(
      messenger.replayMessageViaChainId(
        andromeda,
        target,
        sender,
        '0x',
        0,
        original,
        cap + 1
      ),
      aboveCap
    )
    await messenger.replayMessage(target, sender, '0x', 0, original, cap)
    assert.equal(await queue.getQueueLength(), 2)
  })

  it('keeps the length check but leaves other chains uncapped by Andromeda', async () => {
    const { messenger, queue, sender, target } = await fixture()
    const other = 777
    await assert.rejects(
      messenger.sendMessageViaChainId(
        other,
        target,
        new Uint8Array(5000),
        100_000
      ),
      belowMinimum
    )
    await messenger.sendMessageViaChainId(other, target, '0x', cap + 1)
    await messenger.replayMessageViaChainId(
      other,
      target,
      sender,
      '0x',
      0,
      cap + 1,
      cap + 2
    )
    assert.equal(await queue.getQueueLengthByChainId(other), 2)
    assert.equal(await queue.getQueueLength(), 0)
  })
})
