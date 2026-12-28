// 请求日志的计价显示判据：pricing_snapshot.priced === false 表示「模型没匹配到
// 内置价格目录」（不是 0 元订单）。界面必须把它明确写成「未定价」，不能沿用
// 「0 → -」或「输入 $0 / 输出 $0」的旧呈现。
//
// 历史兼容：旧日志快照没有 priced 字段（或缓存命中只写 {cached:true}），
// 一律按旧口径显示；只有显式 priced === false 才判为未定价。
import { costText, symbolOf } from '@/utils/money'

export function isUnpricedPricing(snapshot: any): boolean {
  return !!snapshot && snapshot.priced === false
}

/** 列表/详情的费用文本：未定价显式写明，其余沿用 costText 的空值语义 */
export function logCostText(
  row: {
    estimated_cost?: string | number | null
    cost_currency?: string | null
    pricing_snapshot?: any
  } | null | undefined,
  decimals?: number
): string {
  if (isUnpricedPricing(row?.pricing_snapshot)) return '未定价'
  return costText(row?.estimated_cost, row?.cost_currency, decimals)
}

/**
 * 详情抽屉「计价」一行的文案。未定价时直接说明「未计算」，
 * 不展示 0 单价与「原价」；其余字段与历史格式一致。
 */
export function pricingSourceText(snapshot: any, fmtAt: (v: string) => string): string {
  const s = snapshot
  if (!s) return ''
  if (isUnpricedPricing(s)) {
    const parts = ['未定价：该模型未匹配内置价格目录，本次费用未计算']
    if (s.resolved_at) parts.push('计价时刻 ' + fmtAt(s.resolved_at))
    return parts.join('；')
  }
  // 库里可能是 {}（早期版本对这个字段写过空对象）：没有单价就没有「计价」可讲
  if (s.input_per_1m == null && s.input == null) return ''
  const parts: string[] = []
  const sym = symbolOf(s.currency)
  parts.push('输入 ' + sym + (s.input_per_1m ?? s.input) + ' / 输出 ' + sym + (s.output_per_1m ?? s.output) + ' 每 1M')
  if (Number(s.fixed_multiplier) && Number(s.fixed_multiplier) !== 1) {
    parts.push('固定倍率 ×' + s.fixed_multiplier)
  }
  if (s.peak_applied) {
    parts.push('命中时段：' + (s.peak_label || '未命名') + ' ×' + s.multiplier)
  } else if (s.multiplier_source === 'fixed') {
    parts.push('按固定倍率 ×' + s.multiplier)
  } else {
    parts.push('原价')
  }
  if (s.resolved_at) parts.push('计价时刻 ' + fmtAt(s.resolved_at))
  return parts.join('；')
}
