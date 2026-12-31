/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { describe, expect, test } from 'vitest'

import { PAYMENT_TYPES } from '../constants'
import type { TopupInfo } from '../types'
import {
  dispatchSelectedPayment,
  getLowestTopupAmount,
  getPaymentMinimum,
  isStripePayment,
  isWaffoPayment,
  isWaffoPancakePayment,
} from './payment'

function createTopupInfo(overrides: Partial<TopupInfo> = {}): TopupInfo {
  return {
    enable_online_topup: true,
    enable_stripe_topup: false,
    pay_methods: [],
    min_topup: 1,
    stripe_min_topup: 1,
    amount_options: [],
    discount: {},
    ...overrides,
  }
}

describe('payment type classification', () => {
  test('keeps Waffo and Waffo Pancake on their dedicated flows', () => {
    expect(isWaffoPayment(PAYMENT_TYPES.WAFFO)).toBe(true)
    expect(isWaffoPayment(PAYMENT_TYPES.WAFFO_PANCAKE)).toBe(false)
    expect(isWaffoPancakePayment(PAYMENT_TYPES.WAFFO_PANCAKE)).toBe(true)
    expect(isWaffoPancakePayment(PAYMENT_TYPES.WAFFO)).toBe(false)
    expect(isStripePayment(PAYMENT_TYPES.STRIPE)).toBe(true)
  })
})

describe('payment method minimums', () => {
  test('uses the smallest minimum accepted by a visible payment method', () => {
    const topupInfo = createTopupInfo({
      min_topup: 10,
      stripe_min_topup: 1,
      pay_methods: [
        { name: 'Alipay', type: 'alipay' },
        { name: 'Stripe', type: 'stripe' },
      ],
    })

    expect(getLowestTopupAmount(topupInfo)).toBe(1)
  })

  test('honors a method-specific minimum over the gateway default', () => {
    const topupInfo = createTopupInfo({
      pay_methods: [{ name: 'Alipay', type: 'alipay', min_topup: 50 }],
    })

    expect(getLowestTopupAmount(topupInfo)).toBe(50)
    expect(getPaymentMinimum(topupInfo, topupInfo.pay_methods[0])).toBe(50)
  })

  test('never allows a method minimum below its gateway minimum', () => {
    const topupInfo = createTopupInfo({
      min_topup: 10,
      stripe_min_topup: 20,
      waffo_pancake_min_topup: 30,
    })

    expect(
      getPaymentMinimum(topupInfo, {
        type: 'alipay',
        min_topup: 1,
      })
    ).toBe(10)
    expect(
      getPaymentMinimum(topupInfo, {
        type: 'stripe',
        min_topup: 1,
      })
    ).toBe(20)
    expect(
      getPaymentMinimum(topupInfo, {
        type: 'waffo_pancake',
        min_topup: 1,
      })
    ).toBe(30)
  })
})

describe('payment dispatch', () => {
  test('keeps the selected Waffo method index through confirmation', async () => {
    const calls: string[] = []
    const success = await dispatchSelectedPayment(
      { name: 'Waffo Card', type: PAYMENT_TYPES.WAFFO },
      120,
      3,
      {
        regular: async () => {
          calls.push('regular')
          return false
        },
        waffo: async (amount, index) => {
          calls.push(`waffo:${amount}:${index}`)
          return true
        },
        waffoPancake: async () => {
          calls.push('pancake')
          return false
        },
      }
    )

    expect(success).toBe(true)
    expect(calls).toEqual(['waffo:120:3'])
  })

  test('does not create a Waffo order without a selected method index', async () => {
    let called = false
    const success = await dispatchSelectedPayment(
      { name: 'Waffo Card', type: PAYMENT_TYPES.WAFFO },
      120,
      null,
      {
        regular: async () => false,
        waffo: async () => {
          called = true
          return true
        },
        waffoPancake: async () => false,
      }
    )

    expect(success).toBe(false)
    expect(called).toBe(false)
  })
})
