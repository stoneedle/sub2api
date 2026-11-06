import { describe, expect, it, vi } from 'vitest'
import { formatCurrency } from '../format'
vi.mock('@/i18n', () => ({ getLocale: () => 'en', i18n: { global: { t: (key: string) => key } } }))
describe('currency formatting', () => {
  it('defaults site amounts and empty values to CNY while preserving explicit foreign currencies', () => {
    expect(formatCurrency(1.25)).toBe('¥1.25')
    expect(formatCurrency(null)).toBe('¥0.00')
    expect(formatCurrency(undefined)).toBe('¥0.00')
    expect(formatCurrency(1.25, 'USD')).toBe('$1.25')
  })

  it('preserves explicit ledger precision without displaying binary toFixed artifacts', () => {
    expect(formatCurrency(0.00000001, 'USD', 8)).toBe('$0.00000001')
    expect(formatCurrency(999999999999.9999, 'USD', 8)).toBe('$999,999,999,999.99990000')
    expect(formatCurrency(1.25, 'CNY')).toBe('¥1.25')
  })
})
