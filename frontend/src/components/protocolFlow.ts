import { protocolLabel } from '@/api/types'

// 协议链路展示判据（纯函数 + 单测，见 protocolFlow.spec.ts）。
//
// 为什么不能再用 inbound_protocol === upstream_protocol 判断「原协议直通」：
//  1. 历史上 Responses→Responses 会先转 OpenAI Chat 再转回 Responses，协议名相等但
//     报文经过了有损往返（字段丢失），并不是直通；
//  2. 缓存命中时根本没有打上游，日志里 upstream_protocol 为空，也不能显示成直通。
// 后端落库的 protocol_passthrough 记录「响应是否原样字节直通（未过协议转换器）」，
// 前端只按这个标志与协议名如实区分四种状态。

export interface ProtocolFlowInput {
  cache_hit?: boolean
  inbound_protocol?: string | null
  upstream_protocol?: string | null
  protocol_passthrough?: boolean | null
}

export interface ProtocolFlowView {
  /** 入站协议显示名（缺省回落 openai-chat，与列表展示口径一致） */
  inbound: string
  /** 出站协议显示名；缓存命中/未打上游时回落入站名，仅用于胶囊展示 */
  upstream: string
  /** 胶囊文案 */
  label: string
  /** 样式类后缀：is-direct（真直通）/ is-trans（协议转译）/ is-relay（经通用语转发）/ is-cache（缓存重放） */
  tone: 'is-direct' | 'is-trans' | 'is-relay' | 'is-cache'
  /** 悬停说明，解释「协议名相同但没标直通」这类容易误读的情况 */
  title: string
}

export function protocolFlowView(log: ProtocolFlowInput): ProtocolFlowView {
  const inbound = (log.inbound_protocol || '').trim() || 'openai-chat'
  const upstreamRaw = (log.upstream_protocol || '').trim()

  if (log.cache_hit) {
    return {
      inbound,
      upstream: upstreamRaw || inbound,
      label: '缓存重放',
      tone: 'is-cache',
      title: '本次响应来自缓存，未请求上游；标签不代表上游实际使用的协议'
    }
  }

  const upstream = upstreamRaw || inbound
  if (log.protocol_passthrough) {
    return {
      inbound,
      upstream,
      label: '原协议直通',
      tone: 'is-direct',
      title: '请求按上游原生格式发出，响应未经过协议格式转换、原样透传'
    }
  }

  if (upstreamRaw && upstreamRaw !== inbound) {
    return {
      inbound,
      upstream,
      label: '协议转译',
      tone: 'is-trans',
      title: '入站协议与上游出站协议不同，请求与响应均做了格式转换'
    }
  }

  return {
    inbound,
    upstream,
    label: '经通用语处理',
    tone: 'is-relay',
    title: upstreamRaw
      ? '入站与出站协议名相同，但本次经过站内通用语转换（非原协议字节直通）'
      : '本次未连接到上游（例如无可用渠道或本地失败），没有实际出站协议'
  }
}

/** 密钥「限定上游协议」徽标的紧凑文案（表格窄列用，完整名放 title/tooltip）。 */
export function upstreamPinShortLabel(value?: string | null): string {
  switch ((value || '').trim()) {
    case 'openai-responses':
      return 'Responses'
    case 'openai-chat':
      return 'Chat'
    case 'anthropic-messages':
      return 'Anthropic'
    case 'gemini-generateContent':
      return 'Gemini'
    case 'custom':
      return '自定义'
    default:
      return value ? protocolLabel(value) : ''
  }
}

/** 密钥表单里「限定上游协议」的说明文案；未限定返回空串。 */
export function upstreamPinHint(value?: string | null): string {
  const pin = (value || '').trim()
  if (!pin) return ''
  const base = `严格限定：仅把请求发给实际出站协议为「${protocolLabel(pin)}」的上游凭据（密钥留空协议时按渠道默认协议判定）。首跳、故障重试、冷却接管都不会跨协议降级；无匹配凭据时直接报无可用渠道。`
  if (pin === 'openai-responses') {
    return base + ' 客户端调 /v1/responses 时将按原生 Responses 报文直通（不做 Chat 往返转换）。'
  }
  return base
}

