// 指纹检测页的纯逻辑：凭据筛选、模型范围、请求校验与结果格式化。
// 放在独立模块而不是 .vue 里，是为了让这些判据能在单测里逐条钉住
// （与 components/channelKeys.ts 同一做法）。
import { API_KEY_UPSTREAM_PROTOCOLS, protocolLabel } from '@/api/types'
import { testableModels, type ChannelKeyDraft } from '@/components/channelKeys'

// 与后端 chatChannelProtocols 同一口径：指纹检测只支持文本对话凭据。
// 复用 types.ts 里「下游密钥可限定的上游协议」清单（已排除 embeddings），
// 避免另维护一份协议列表。
const TEXT_PROTOCOLS = new Set(
  API_KEY_UPSTREAM_PROTOCOLS.map((p) => p.value).filter(Boolean)
)

/**
 * 可用于指纹检测的已保存凭据：必须有非零 id，且协议是文本对话协议。
 * 启用的凭据排在前面（停用凭据仍允许手动选择，但不会自动成为默认项）；
 * 同组内保持接口返回的顺序（priority, id）。
 */
export function selectableFingerprintKeys(
  keys: ChannelKeyDraft[] | null | undefined
): ChannelKeyDraft[] {
  const list = Array.isArray(keys) ? keys : []
  const eligible = list.filter(
    (k) => (Number(k.id) || 0) > 0 && TEXT_PROTOCOLS.has(String(k.protocol ?? '').trim())
  )
  return [...eligible].sort((a, b) => {
    const ae = a.enabled !== false ? 1 : 0
    const be = b.enabled !== false ? 1 : 0
    return be - ae
  })
}

/** 默认凭据：第一把启用的已保存文本凭据；没有则为 0（要求用户显式选择） */
export function defaultFingerprintKeyId(keys: ChannelKeyDraft[] | null | undefined): number {
  const first = selectableFingerprintKeys(keys).find(
    (k) => k.enabled !== false && (Number(k.id) || 0) > 0
  )
  return first ? Number(first.id) : 0
}

/** 凭据下拉的标签：名称 + 协议 + 状态（停用 / 冷却中） */
export function fingerprintKeyLabel(key: ChannelKeyDraft): string {
  const id = Number(key.id) || 0
  const name = String(key.name ?? '').trim() || (id > 0 ? `密钥 #${id}` : '未保存凭据')
  const parts = [name, protocolLabel(key.protocol) || String(key.protocol ?? '').trim() || '未知协议']
  if (key.enabled === false) parts.push('停用')
  const cooldown = Number(key.cooldown_ms) || 0
  if (cooldown > 0) parts.push('冷却 ' + Math.ceil(cooldown / 1000) + 's')
  return parts.join(' · ')
}

/**
 * 指定凭据范围内的启用对外模型。
 *
 * 复用 testableModels（与渠道测试连通性同口径）：keyId 必须是已保存的文本凭据，
 * 否则返回空数组；key_id = 0 的「自动」模式在这里不允许（接口要求 key_id 非零）。
 */
export function fingerprintModelsFor(
  enabledModels: string[] | null | undefined,
  keys: ChannelKeyDraft[] | null | undefined,
  keyId?: number | null
): string[] {
  const wanted = Number(keyId) || 0
  if (wanted <= 0) return []
  const list = Array.isArray(keys) ? keys : []
  const key = list.find((k) => (Number(k.id) || 0) === wanted)
  if (!key || !TEXT_PROTOCOLS.has(String(key.protocol ?? '').trim())) return []
  return testableModels(
    (Array.isArray(enabledModels) ? enabledModels : []).map((m) => String(m)),
    list,
    wanted
  )
}

/** 切换凭据后尽量保留当前模型；当前模型不在新范围内时回退到第一个模型 */
export function pickFingerprintModel(
  models: string[] | null | undefined,
  current?: string | null
): string {
  const list = Array.isArray(models) ? models : []
  const cur = String(current ?? '')
  if (cur && list.includes(cur)) return cur
  return list[0] || ''
}

export interface FingerprintInput {
  channelId?: number | null
  keyId?: number | null
  model?: string | null
}

/** 提交前校验；返回第一条错误文案，空串表示通过。key_id 必须非零。 */
export function validateFingerprintInput(input: FingerprintInput): string {
  const channelId = Number(input.channelId) || 0
  if (!Number.isInteger(channelId) || channelId <= 0) return '请选择已保存的渠道'
  const keyId = Number(input.keyId) || 0
  if (!Number.isInteger(keyId) || keyId <= 0) return '请选择已保存的凭据（key_id 必须非零）'
  if (!String(input.model ?? '').trim()) return '请选择该凭据范围内的启用模型'
  return ''
}

/** 模型映射文案：对外模型与上游模型同名时明确标出「同名」 */
export function formatModelMapping(
  model: string | null | undefined,
  upstreamModel: string | null | undefined
): string {
  const pub = String(model ?? '').trim() || '—'
  const upstream = String(upstreamModel ?? '').trim()
  if (!upstream || upstream === pub) return `${pub}（同名）`
  return `${pub} → ${upstream}`
}

/** 原始排序分：保留 4 位小数；非有限值显示破折号 */
export function formatScore(score: number | null | undefined): string {
  if (score === null || score === undefined) return '—'
  const n = Number(score)
  if (!Number.isFinite(n)) return '—'
  return n.toFixed(4)
}

/**
 * 可空概率：参考库内的闭集校准概率（0..1），null 表示该结论下不可用。
 * 显示为百分比，空值统一用「—」，避免把 null 误读成 0。
 */
export function formatProbability(probability: number | null | undefined): string {
  if (probability === null || probability === undefined) return '—'
  const n = Number(probability)
  if (!Number.isFinite(n)) return '—'
  return (n * 100).toFixed(2) + '%'
}

export interface DecisionMeta {
  label: string
  tagColor: string
  description: string
}

/** 检测结论的展示文案 */
export function decisionMeta(decision: string | null | undefined): DecisionMeta {
  switch (decision) {
    case 'scored':
      return { label: '已评分', tagColor: 'green', description: '样本均被接受，候选排名来自参考库评分。' }
    case 'partial':
      return {
        label: '部分评分',
        tagColor: 'orange',
        description: '只有部分样本被接受，评分仅基于已接受样本，参考价值有限。'
      }
    case 'unscorable':
      return { label: '无法评分', tagColor: 'red', description: '没有足够的有效样本，无法给出可靠候选。' }
    case 'not_model':
      return { label: '非模型回复', tagColor: 'default', description: '回复内容不像模型输出，未参与参考库评分。' }
    default:
      return {
        label: String(decision ?? '').trim() || '未知结果',
        tagColor: 'default',
        description: '未知的检测结论。'
      }
  }
}
