import { describe, expect, it } from 'vitest'
import { isUnpricedPricing, logCostText, pricingSourceText } from './logPricing'

const fmtAt = (v: string) => 'T(' + v + ')'

describe('日志未定价判据（pricing_snapshot.priced === false）', () => {
  it('只有显式 priced === false 才判为未定价', () => {
    expect(isUnpricedPricing({ priced: false })).toBe(true)
    expect(isUnpricedPricing({ priced: true })).toBe(false)
    expect(isUnpricedPricing({})).toBe(false)
    expect(isUnpricedPricing({ cached: true })).toBe(false)
    expect(isUnpricedPricing(null)).toBe(false)
    expect(isUnpricedPricing(undefined)).toBe(false)
  })

  it('列表/详情费用显式写「未定价」，不显示成 0 或 -', () => {
    const row = { estimated_cost: '0', cost_currency: 'USD', pricing_snapshot: { priced: false } }
    expect(logCostText(row, 4)).toBe('未定价')
    expect(logCostText(row)).toBe('未定价')
    // 即使旧数据里金额列留下了非零值，未定价快照也明确标注未定价
    expect(logCostText({ ...row, estimated_cost: '0.1234' }, 4)).toBe('未定价')
  })

  it('历史日志/正常快照沿用旧口径（0 → -，正数按币种显示，四位可选）', () => {
    expect(logCostText({ estimated_cost: 0, cost_currency: 'USD', pricing_snapshot: {} }, 4)).toBe('-')
    expect(logCostText({ estimated_cost: '0.1234', cost_currency: 'USD', pricing_snapshot: { priced: true } }, 4)).toBe('$0.1234')
    expect(logCostText({ estimated_cost: '0.1234567', cost_currency: 'USD' })).toBe('$0.1235')
    expect(logCostText({ estimated_cost: '0.000938', cost_currency: 'USD', pricing_snapshot: { cached: true } }, 4)).toBe('$0.0009')
  })
})

describe('日志详情「计价」一行', () => {
  it('未定价：写清未匹配目录且费用未计算，不展示 0 单价/原价', () => {
    const text = pricingSourceText(
      {
        priced: false,
        currency: 'USD',
        input_per_1m: '0.000000',
        output_per_1m: '0.000000',
        multiplier: '1.000000',
        resolved_at: '2026-12-28T10:00:00+08:00'
      },
      fmtAt
    )
    expect(text).toContain('未定价')
    expect(text).toContain('未计算')
    expect(text).toContain('T(2026-12-28T10:00:00+08:00)')
    expect(text).not.toContain('原价')
    expect(text).not.toContain('输入')
  })

  it('历史快照（无 priced 字段）保持原格式：单价 + 原价 + 计价时刻', () => {
    const text = pricingSourceText(
      {
        currency: 'USD',
        input_per_1m: '0.140000',
        output_per_1m: '0.280000',
        multiplier: '1.000000',
        multiplier_source: 'none',
        resolved_at: '2026-12-28T10:00:00Z'
      },
      fmtAt
    )
    expect(text).toBe('输入 $0.140000 / 输出 $0.280000 每 1M；原价；计价时刻 T(2026-12-28T10:00:00Z)')
  })

  it('固定倍率与时段倍率的历史呈现不变', () => {
    expect(
      pricingSourceText(
        { currency: 'USD', input_per_1m: '0.1', output_per_1m: '0.2', fixed_multiplier: '1.5', multiplier: '1.5', multiplier_source: 'fixed' },
        fmtAt
      )
    ).toContain('固定倍率 ×1.5；按固定倍率 ×1.5')
    expect(
      pricingSourceText(
        {
          currency: 'USD',
          input_per_1m: '0.1',
          output_per_1m: '0.2',
          peak_applied: true,
          peak_label: '峰时',
          multiplier: '2'
        },
        fmtAt
      )
    ).toContain('命中时段：峰时 ×2')
  })

  it('空快照/兼容旧格式不抛错', () => {
    expect(pricingSourceText(null, fmtAt)).toBe('')
    expect(pricingSourceText({}, fmtAt)).toBe('')
    expect(pricingSourceText({ cached: true }, fmtAt)).toBe('')
    expect(pricingSourceText({ input: '1', output: '2', currency: 'CNY' }, fmtAt)).toContain('输入 ¥1 / 输出 ¥2 每 1M')
  })
})
