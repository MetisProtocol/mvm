import assert from 'node:assert/strict'
import { Logger } from '@eth-optimism/common-ts'
import { L2Provider } from '@metis.io/core-utils'
import { BlockParams, ethers } from 'ethersv6'
import sinon from 'sinon'

import { TransactionBatchSubmitterInbox } from '../../src/batch-submitter/tx-batch-submitter-inbox'

// First transaction with empty rawTransaction in Andromeda block 23499832.
const rpcTx = {
  hash: '0x8d15715d18a3fde810488f15507e382d7fddb9f5abf834e57eb0decd1ba1a98a',
  from: '0x52425e1d32ef1e2282e2dc9cdfa5f6eaaa733fb0',
  to: '0xea32a96608495e54156ae48931a7c20f0dcc1a21',
  nonce: '0x1',
  gas: '0x493e0',
  gasPrice: '0x59ced55e6',
  value: '0x0',
  input:
    '0x40c10f1900000000000000000000000052425e1d32ef1e2282e2dc9cdfa5f6eaaa733fb000000000000000000000000000000000000000000000000000000382525d2095',
  v: '0x8a4',
  r: '0x18cd72b969048aba20032dd84053894ef7138618dade856b1440172de09f6a14',
  s: '0x2171240d9160517134f8442d667859c44bf23ef5d82210b641d075ab1755cb56',
  l1BlockNumber: '0x195791d',
  l1Timestamp: '0x6b164fd6',
  index: '0x1669437',
  queueIndex: '0x0',
  queueOrigin: 'sequencer',
  rawTransaction: '0x',
}

const signedTx = ethers.encodeRlp([
  '0x01',
  '0x059ced55e6',
  '0x0493e0',
  rpcTx.to,
  '0x',
  rpcTx.input,
  '0x08a4',
  rpcTx.r,
  rpcTx.s,
])

describe('TransactionBatchSubmitterInbox', () => {
  const blockNumber = 23499832
  const prepare = (tx: typeof rpcTx, useBlob: boolean) => {
    const l2Provider = new L2Provider()
    const block = l2Provider._wrapBlock(
      {
        number: ethers.toQuantity(blockNumber),
        hash: ethers.ZeroHash,
        parentHash: ethers.ZeroHash,
        timestamp: rpcTx.l1Timestamp,
        miner: ethers.ZeroAddress,
        gasLimit: rpcTx.gas,
        gasUsed: rpcTx.gas,
        difficulty: '0x2',
        extraData: '0x',
        transactions: [tx],
      } as unknown as BlockParams,
      ethers.Network.from(1088)
    )
    sinon.stub(l2Provider, 'getBlock').resolves(block)
    const l1Provider = new ethers.JsonRpcProvider()
    sinon.stub(l1Provider, 'getBlock').resolves(block)
    sinon.stub(l1Provider, 'getBlockNumber').resolves(blockNumber)

    const submitter = new TransactionBatchSubmitterInbox(
      null,
      null,
      ethers.ZeroAddress,
      l1Provider,
      l2Provider,
      new Logger({ name: 'inbox-test', level: 'silent' }),
      100_000,
      0,
      false
    )
    submitter.initChainId(1n, 1088n)
    return submitter['_generateSequencerBatchParams'](
      useBlob,
      blockNumber,
      blockNumber + 1,
      68804
    )
  }

  for (const useBlob of [true, false]) {
    it(`packs an empty rawTransaction like the original signed transaction in ${
      useBlob ? 'a blob' : 'calldata'
    }`, async () => {
      assert.equal(ethers.keccak256(signedTx), rpcTx.hash)
      const [expected] = await prepare(
        { ...rpcTx, rawTransaction: signedTx },
        useBlob
      )
      const [actual] = await prepare(rpcTx, useBlob)
      assert.equal(actual.batch[0].txs[0].rawTransaction, signedTx)
      assert.equal(actual.inputData, expected.inputData)
      assert.deepEqual(
        actual.blobTxData.flatMap((tx) => tx.frames.map((frame) => frame.data)),
        expected.blobTxData.flatMap((tx) =>
          tx.frames.map((frame) => frame.data)
        )
      )
    })
  }

  it('rejects RPC transaction fields that cannot reproduce the mined hash', async () => {
    await assert.rejects(
      prepare({ ...rpcTx, input: '0x' }, false),
      /hash mismatch/
    )
  })
})
