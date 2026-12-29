// 渠道多密钥的前端纯逻辑：回填、提交载荷、校验、模型探测凭据选择与连通性测试的
// 模型适配。放在独立模块而不是 .vue 里，是为了让这些判据能在单测里逐条钉住。
//
// 后端契约（backend/internal/api/admin_channel_keys.go、admin_channel_probe.go、
// admin_channel_models.go）：
//   - 每把密钥：id / name(1..64) / api_key / no_auth / enabled / priority(0..9999)
//     / models（[] 表示全部模型；非空是白名单对外名的子集）/ protocol（必填，每把密钥显式指定）
//   - 渠道不再存在「默认上游协议」，protocol 不允许为空串「跟随渠道」
//   - 新建空 api_key 必须显式 no_auth:true；已保存密钥提交空 api_key 表示保持原密文
//   - 编辑必须保留原 id，且至少保留一把启用的密钥
//   - GET /channels/:id/models/discover?key_id=… 只探测已保存凭据；表单凭据走
//     POST /channels/models/discover
//   - POST /channels/:id/test 用 key_id 指定凭据，所选模型必须在该密钥范围内
//
// 这里刻意不按「当前白名单」悄悄过滤 key.models：如果白名单删/改了模型，过滤后
// 空数组会被后端解释为「全部模型」—— 静默扩权。把失效引用留在范围里并明确报错，
// 由用户重新选择范围或删除密钥。
import { PROTOCOLS } from '@/api/types'

export interface ChannelKeyDraft {
  id?: number
  name: string
  api_key: string
  api_key_hint?: string
  no_auth?: boolean
  enabled: boolean
  priority: number
  models: string[]
  /** 该密钥的上游协议，必填；不再有「空串跟随渠道」 */
  protocol: string
  /** 接口回填时记录的已保存协议，用于判断编辑中协议是否改过 */
  protocol_saved?: string
  /** 接口返回 models:null/非数组时置位：不能静默当作 []（=全部模型） */
  modelsInvalid?: boolean
  cooldown_ms?: number
}

export interface ChannelKeyPayload {
  id: number
  name: string
  api_key: string
  no_auth: boolean
  enabled: boolean
  priority: number
  models: string[]
  protocol: string
}

// 允许的密钥协议与后端 model.ValidChannelKeyProtocol 同一份来源（不含空串）。
const VALID_KEY_PROTOCOLS = new Set(PROTOCOLS.map((p) => p.value))

export const KEY_NAME_MAX = 64
export const KEY_PRIORITY_MIN = 0
export const KEY_PRIORITY_MAX = 9999

function trimText(v: unknown): string {
  return String(v ?? '').trim()
}

/** 新建渠道的初始密钥：没有 api_key 也没有 no_auth，保存前要求用户显式二选一。
 *  协议默认未选（空串），要求用户显式选择；也可由调用方传入模板协议预填。 */
export function defaultKeyDraft(protocol = ''): ChannelKeyDraft {
  return { name: '默认密钥', api_key: '', no_auth: false, enabled: true, priority: 0, models: [], protocol }
}

function nextKeyName(keys: ChannelKeyDraft[]): string {
  const used = new Set((keys || []).map((k) => trimText(k.name)))
  let n = (keys || []).length + 1
  let name = '密钥 ' + n
  while (used.has(name)) {
    n++
    name = '密钥 ' + n
  }
  return name
}

/** 新增一把空白密钥：默认不启用免密，用户必须填 key 或显式勾免密。
 *  协议优先预填同渠道已有密钥的显式协议作为起点（保存后即固定在本密钥上），没有则留空待选。 */
export function nextKeyDraft(keys: ChannelKeyDraft[]): ChannelKeyDraft {
  const prefillProtocol = (keys || []).map((k) => trimText(k.protocol)).find((p) => p !== '') || ''
  return {
    name: nextKeyName(keys || []),
    api_key: '',
    no_auth: false,
    enabled: true,
    priority: Math.min(KEY_PRIORITY_MAX, (keys || []).length),
    models: [],
    protocol: prefillProtocol
  }
}

/**
 * 把接口返回的密钥（GET /channels、GET /channels/:id/keys）规整成表单草稿。
 * 明文从不下发：api_key 一定置空；api_key_hint 与 cooldown_ms 原样带进面板。
 */
export function normaliseKeyDrafts(items: any[] | null | undefined): ChannelKeyDraft[] {
  if (!Array.isArray(items)) return []
  return (items || []).map((raw: any) => {
    const src = raw || {}
    const rawModels = src.models
    const modelsOk = Array.isArray(rawModels)
    const protocol = trimText(src.protocol)
    const k: ChannelKeyDraft = {
      name: String(src.name ?? ''),
      api_key: '',
      api_key_hint: String(src.api_key_hint ?? ''),
      no_auth: !!src.no_auth,
      enabled: src.enabled !== false,
      priority: Number(src.priority) || 0,
      models: modelsOk ? Array.from(rawModels, (m: any) => String(m)) : [],
      protocol,
      // 标记回填时的协议，planModelDiscover 据此判断是否改过
      protocol_saved: protocol,
      cooldown_ms: Number(src.cooldown_ms) || 0
    }
    // 缺省 / null / 非数组都不是「全部模型」：标为失效，由编辑面板报错并拦住保存
    if (!modelsOk) k.modelsInvalid = true
    const id = Number(src.id) || 0
    if (id > 0) k.id = id
    return k
  })
}

/** 提交给渠道整表接口的 keys 载荷（字段名与后端 channelKeyPayload 标签一致） */
export function keysPayload(keys: ChannelKeyDraft[]): ChannelKeyPayload[] {
  return (keys || []).map((k) => ({
    id: Number(k.id) || 0,
    name: trimText(k.name),
    // 已保存密钥留空保持原密文；新建密钥必须已通过 no_auth 校验
    api_key: String(k.api_key ?? ''),
    no_auth: !!k.no_auth,
    enabled: k.enabled !== false,
    priority: Number(k.priority) || 0,
    // 不按白名单过滤：失效引用必须显式报错，不能收窄成 []（=全部）
    models: Array.from(k.models || [], (m) => trimText(m)),
    // 每把密钥独立协议：始终显式提交非空 protocol（空串由保存前校验拦截）
    protocol: trimText(k.protocol)
  }))
}

/** 每行的校验错误（无错为空串）。用于编辑面板内联提示与保存前统一校验。 */
export function keyDraftError(
  key: ChannelKeyDraft,
  index: number,
  keys: ChannelKeyDraft[],
  allowedModels: string[]
): string {
  const name = trimText(key.name)
  if (!name) return '密钥名称必填（1–64 个字符）'
  if (Array.from(name).length > KEY_NAME_MAX) return '密钥名称最长 ' + KEY_NAME_MAX + ' 个字符'
  const sameName = (keys || []).filter((k) => trimText(k.name) === name).length
  if (sameName > 1) return '密钥名称重复：' + name

  const pr = Number(key.priority)
  if (!Number.isInteger(pr) || pr < KEY_PRIORITY_MIN || pr > KEY_PRIORITY_MAX) {
    return '优先级须为 ' + KEY_PRIORITY_MIN + '–' + KEY_PRIORITY_MAX + ' 的整数'
  }

  const protocol = trimText(key.protocol)
  if (!protocol) return '请选择上游协议（每把密钥都必须指定自己的协议）'
  if (!VALID_KEY_PROTOCOLS.has(protocol)) {
    return '不支持的密钥上游协议：' + protocol
  }

  const allowed = new Set((allowedModels || []).map((m) => trimText(m)).filter(Boolean))
  const stale = Array.from(key.models || [], (m) => trimText(m)).filter((m) => !allowed.has(m))
  if (stale.length > 0) {
    return '模型范围引用了不在白名单的模型：' + stale.join('、') + '（请重新选择范围；留空表示全部模型）'
  }
  if (key.modelsInvalid) {
    return '模型范围未加载（接口返回 models:null）：请重新选择范围再保存，不能当作全部模型'
  }

  const apiKey = trimText(key.api_key)
  if (key.no_auth && apiKey) return '已选免密，不能再填写 API Key'
  if (!key.no_auth && !apiKey && !trimText(key.api_key_hint)) {
    return key.id
      ? '请填写 API Key，或显式开启免密'
      : '新密钥请填写 API Key，或显式开启免密（不发送鉴权头）'
  }
  return ''
}

export function keyDraftErrors(keys: ChannelKeyDraft[], allowedModels: string[]): string[] {
  return (keys || []).map((k, i) => keyDraftError(k, i, keys || [], allowedModels))
}

/** 保存前校验整个 keys 表。返回第一条错误文案；null 表示通过。 */
export function validateKeysForSave(keys: ChannelKeyDraft[], allowedModels: string[]): string | null {
  const list = keys || []
  if (!list.length) return '至少需要一把渠道密钥'
  for (let i = 0; i < list.length; i++) {
    const k = list[i]
    const err = keyDraftError(k, i, list, allowedModels)
    if (err) {
      const name = trimText(k.name) || '第 ' + (i + 1) + ' 把'
      return '密钥「' + name + '」' + err
    }
  }
  if (!list.some((k) => k.enabled !== false)) {
    return '请至少保留一把启用的密钥，暂停整个渠道请停用渠道'
  }
  return null
}

// ---- 模型探测：选中的凭据走 GET 还是 POST ----

export interface DiscoverConfigInput {
  base_url: string
  proxy_id?: number
}

export interface ModelDiscoverPlan {
  kind: 'saved' | 'post' | 'error'
  keyId?: number
  payload?: {
    base_url: string
    protocol: string
    api_key: string
    proxy_id: number
  }
  message?: string
}

/**
 * 决定探测请求怎么发：
 *   - 已保存渠道 + 地址/协议/代理未改 + 选中的是已保存凭据（留空 api_key，保持原密文）
 *     → GET /channels/:id/models/discover?key_id=…
 *   - 其余（新建、连接参数已改、或表单里填了新 API Key / 免密）
 *     → POST /channels/models/discover，带表单里的连接参数与所选凭据的明文
 *
 * 已保存的普通密钥在连接参数改动后，前端拿不到明文（只有掩码），不能静默用空
 * API Key 发 POST —— 那会把鉴权头丢掉。此时要求重新填写 API Key 或先保存渠道。
 */
export function planModelDiscover(args: {
  channelId?: number | null
  matchSaved?: boolean
  config?: DiscoverConfigInput | null
  key?: Partial<ChannelKeyDraft> | null
}): ModelDiscoverPlan {
  const key = args.key
  if (!key) return { kind: 'error', message: '请先添加一把上游密钥，再获取模型列表' }
  const apiKey = trimText(key.api_key)
  if (key.no_auth && apiKey) {
    return { kind: 'error', message: '所选密钥已开启免密，不能再填写 API Key' }
  }
  const channelId = Number(args.channelId) || 0
  const saved = !!args.matchSaved
  const keyId = Number(key.id) || 0
  const config = args.config
  const baseUrl = trimText(config?.base_url)
  const keyProtocol = trimText(key.protocol)
  if (!keyProtocol || !VALID_KEY_PROTOCOLS.has(keyProtocol)) {
    return { kind: 'error', message: '请先为所选密钥选择有效的上游协议，再获取模型列表' }
  }
  const savedKeyProtocol = key.protocol_saved === undefined || key.protocol_saved === null
    ? keyProtocol
    : trimText(key.protocol_saved)
  // 探测协议只看这把密钥自己的协议，不再读取渠道协议
  const effectiveProtocol = keyProtocol
  // 显式免密走表单探测，不能因为有旧 ID 而发送切换前的凭据。
  if (channelId > 0 && saved && keyId > 0 && !apiKey && !key.no_auth) {
    // 保存值探测（GET ?key_id=）会用库里的旧密钥协议；协议改过又没有新明文时，
    // 临时 POST 会丢鉴权头，只能要求先保存渠道或重新填写 API Key。
    if (effectiveProtocol !== savedKeyProtocol) {
      return {
        kind: 'error',
        message: '密钥的上游协议已修改：请先保存渠道，或重新填写这把密钥的 API Key 后再探测'
      }
    }
    if (!trimText(key.api_key_hint)) return { kind: 'error', message: '请填写 API Key 或开启免密' }
    return { kind: 'saved', keyId }
  }
  if (!baseUrl) return { kind: 'error', message: '请先填写上游地址，再获取模型列表' }
  if (!apiKey && !key.no_auth) {
    if (keyId > 0 || trimText(key.api_key_hint)) {
      return {
        kind: 'error',
        message: '已修改上游地址、协议或代理：已保存密钥需在表单里重新填写 API Key 才能探测（或先保存渠道）'
      }
    }
    return { kind: 'error', message: '所选密钥未填写 API Key，请填写或显式开启免密' }
  }
  return {
    kind: 'post',
    payload: {
      base_url: baseUrl,
      // 临时探测必须用这把密钥自己声明的协议
      protocol: effectiveProtocol,
      api_key: apiKey,
      proxy_id: Number(config?.proxy_id) || 0
    }
  }
}

/** 表单的地址/代理是否与已保存渠道一致（GET 已保存凭据的前提；密钥协议变化由 key.protocol_saved 单独比对） */
export function sameUpstreamConfig(
  form: { base_url?: string; proxy_id?: number } | null | undefined,
  saved: { base_url?: string; proxy_id?: number } | null | undefined
): boolean {
  if (!form || !saved) return false
  const normUrl = (v?: string | null) => String(v ?? '').trim().replace(/\/+$/, '')
  return (
    normUrl(form.base_url) === normUrl(saved.base_url) &&
    (Number(form.proxy_id) || 0) === (Number(saved.proxy_id) || 0)
  )
}

// ---- 连通性测试：按所选凭据收窄可选模型 ----

/**
 * 给定渠道启用中的模型名、密钥表与选中的 keyId（0 = 自动），返回可测试的模型。
 *
 * 与后端 pickTestBinding 同口径：
 *   - keyId=0 只考虑启用中的密钥；keyId>0 可测显式选中的停用凭据
 *   - 密钥 models 为空 = 覆盖该渠道全部模型；非空只允许列出的对外名
 *   - 多把启用密钥（自动）取范围并集；只要有一把是全部模型，结果就是全部
 */
export function testableModels(
  enabledModels: string[],
  keys: Partial<ChannelKeyDraft>[] | null | undefined,
  keyId?: number | null
): string[] {
  const models = Array.from(new Set(enabledModels.map(String)))
  const list = Array.from(keys || [])
  const wanted = Number(keyId) || 0
  const scope = wanted > 0
    ? list.filter((k) => (Number(k.id) || 0) === wanted)
    : list.filter((k) => k.enabled !== false)
  if (!scope.length) return []
  let all = false
  const allowed = new Set<string>()
  for (const k of scope) {
    if (k.modelsInvalid || !Array.isArray(k.models)) continue
    const scoped = k.models.map((m) => String(m))
    if (!scoped.length) {
      all = true
      break
    }
    for (const m of scoped) allowed.add(m)
  }
  return all ? models : models.filter((name) => allowed.has(name))
}
