import { describe, expect, it, vi } from 'vitest'
import { formatCurrency } from '../format'
vi.mock('@/i18n', () => ({ getLocale: () => 'en', i18n: { global: { t: (key: string) => key } } }))
describe('explicit gift ledger precision', () => {
  it('preserves a ledger quantum and does not display binary toFixed artifacts on large gifts', () => {
    expect(formatCurrency(0.00000001, 'USD', 8)).toBe('$0.00000001')
    expect(formatCurrency(999999999999.9999, 'USD', 8)).toBe('$999,999,999,999.99990000')
    expect(formatCurrency(1.25)).toBe('$1.25')
  })
})
