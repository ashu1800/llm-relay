import { describe, expect, it } from 'vitest'
import type { ChannelKeyDraft } from './channelKeys'
import {
  decisionMeta,
  defaultFingerprintKeyId,
  fingerprintKeyLabel,
  fingerprintModelsFor,
  formatModelMapping,
  formatProbability,
  formatScore,
  pickFingerprintModel,
  selectableFingerprintKeys,
  validateFingerprintInput
} from './fingerprint'

function mkKey(partial: Partial<ChannelKeyDraft>): ChannelKeyDraft {
  return {
    uid: 'u-' + (partial.id ?? 'new'),
    name: '主凭据',
    api_key: '',
    enabled: true,
    priority: 0,
    protocol: 'openai-chat',
    models: [],
    scope_explicit: false,
    ...partial
  }
}

describe('指纹检测凭据筛选', () => {
  it('只保留已保存（id>0）的文本协议凭据，排除 embeddings 与未知协议', () => {
    const keys = [
      mkKey({ id: 1, protocol: 'openai-embeddings', enabled: true }),
      mkKey({ id: 2, protocol: 'openai-chat', enabled: true }),
      mkKey({ uid: 'unsaved', protocol: 'openai-chat', enabled: true }),
      mkKey({ id: 4, protocol: 'some-unknown', enabled: true })
    ]
    const picked = selectableFingerprintKeys(keys)
    expect(picked.map((k) => k.id)).toEqual([2])
  })

  it('启用凭据排在停用凭据前，同组内保持原顺序', () => {
    const keys = [
      mkKey({ id: 1, protocol: 'openai-chat', enabled: false }),
      mkKey({ id: 2, protocol: 'openai-responses', enabled: true }),
      mkKey({ id: 3, protocol: 'anthropic-messages', enabled: false }),
      mkKey({ id: 4, protocol: 'gemini-generateContent', enabled: true })
    ]
    const picked = selectableFingerprintKeys(keys)
    expect(picked.map((k) => k.id)).toEqual([2, 4, 1, 3])
  })

  it('默认凭据优先选第一把启用的文本凭据；没有启用项时返回 0', () => {
    const keys = [
      mkKey({ id: 1, protocol: 'openai-embeddings', enabled: true }),
      mkKey({ id: 2, protocol: 'openai-chat', enabled: false }),
      mkKey({ id: 3, protocol: 'anthropic-messages', enabled: true })
    ]
    expect(defaultFingerprintKeyId(keys)).toBe(3)
    expect(defaultFingerprintKeyId([mkKey({ id: 2, enabled: false })])).toBe(0)
    expect(defaultFingerprintKeyId([mkKey({ id: 1, protocol: 'openai-embeddings' })])).toBe(0)
    expect(defaultFingerprintKeyId(null)).toBe(0)
  })

  it('文本协议与后端 chatChannelProtocols 同口径（custom 可用，embeddings / 空串不可用）', () => {
    const models = ['m']
    for (const proto of ['openai-chat', 'openai-responses', 'anthropic-messages', 'gemini-generateContent', 'custom']) {
      expect(fingerprintModelsFor(models, [mkKey({ id: 1, protocol: proto })], 1)).toEqual(['m'])
    }
    for (const proto of ['openai-embeddings', '', 'unknown']) {
      expect(fingerprintModelsFor(models, [mkKey({ id: 1, protocol: proto })], 1)).toEqual([])
    }
  })
})

describe('指纹检测模型范围', () => {
  const enabledModels = ['alpha', 'beta', 'gamma', 'beta']
  const keys = [
    mkKey({ id: 11, enabled: true, models: ['beta', 'gamma'], scope_explicit: true }),
    mkKey({ id: 12, enabled: true, models: [], scope_explicit: false }),
    mkKey({ id: 13, protocol: 'openai-embeddings', enabled: true, models: [] }),
    mkKey({ id: 14, protocol: 'anthropic-messages', enabled: false, models: ['alpha'], scope_explicit: true })
  ]

  it('指定已保存文本凭据时只返回该凭据范围内的启用对外模型', () => {
    expect(fingerprintModelsFor(enabledModels, keys, 11)).toEqual(['beta', 'gamma'])
    expect(fingerprintModelsFor(enabledModels, keys, 12)).toEqual(['alpha', 'beta', 'gamma'])
  })

  it('停用凭据仍可手动检测其范围内模型；embeddings / 未知 / 零 id 返回空', () => {
    expect(fingerprintModelsFor(enabledModels, keys, 14)).toEqual(['alpha'])
    expect(fingerprintModelsFor(enabledModels, keys, 13)).toEqual([])
    expect(fingerprintModelsFor(enabledModels, keys, 0)).toEqual([])
    expect(fingerprintModelsFor(enabledModels, keys, 999)).toEqual([])
    expect(fingerprintModelsFor(enabledModels, keys, null)).toEqual([])
  })

  it('切换凭据后保留仍在范围内的当前模型，否则回退到第一个模型', () => {
    expect(pickFingerprintModel(['a', 'b'], 'b')).toBe('b')
    expect(pickFingerprintModel(['a', 'b'], 'c')).toBe('a')
    expect(pickFingerprintModel(['a', 'b'], '')).toBe('a')
    expect(pickFingerprintModel([], 'a')).toBe('')
    expect(pickFingerprintModel(null, 'a')).toBe('')
  })

  it('凭据标签包含协议、停用与冷却状态', () => {
    const label = fingerprintKeyLabel(
      mkKey({ id: 7, name: '主力', protocol: 'anthropic-messages', enabled: false, cooldown_ms: 1500 })
    )
    expect(label).toContain('主力')
    expect(label).toContain('Anthropic Messages')
    expect(label).toContain('停用')
    expect(label).toContain('冷却 2s')
    expect(fingerprintKeyLabel(mkKey({ id: 8, name: '' }))).toContain('密钥 #8')
  })
})

describe('指纹检测请求校验与载荷', () => {
  it('key_id 必须非零，渠道与模型必填', () => {
    expect(validateFingerprintInput({ channelId: 0, keyId: 3, model: 'm' })).toContain('渠道')
    expect(validateFingerprintInput({ channelId: 1, keyId: 0, model: 'm' })).toContain('key_id')
    expect(validateFingerprintInput({ channelId: 1, keyId: -2, model: 'm' })).toContain('key_id')
    expect(validateFingerprintInput({ channelId: 1, keyId: 3, model: '   ' })).toContain('模型')
    expect(validateFingerprintInput({ channelId: 1, keyId: 3, model: 'gpt-x' })).toBe('')
  })
})

describe('指纹检测结果格式化', () => {
  it('模型映射区分同名与改名', () => {
    expect(formatModelMapping('gpt-4o', 'gpt-4o')).toBe('gpt-4o（同名）')
    expect(formatModelMapping('gpt-4o', '')).toBe('gpt-4o（同名）')
    expect(formatModelMapping('gpt-4o', 'gpt-4o-2024-08-06')).toBe('gpt-4o → gpt-4o-2024-08-06')
  })

  it('原始分保留 4 位小数，概率转百分比，null 统一显示破折号', () => {
    expect(formatScore(1.23456)).toBe('1.2346')
    expect(formatScore(-0.5)).toBe('-0.5000')
    expect(formatScore(null)).toBe('—')
    expect(formatScore(Number.NaN)).toBe('—')

    expect(formatProbability(0.91234)).toBe('91.23%')
    expect(formatProbability(0)).toBe('0.00%')
    expect(formatProbability(1)).toBe('100.00%')
    expect(formatProbability(null)).toBe('—')
    expect(formatProbability(undefined)).toBe('—')
    expect(formatProbability(Number.NaN)).toBe('—')
  })

  it('四种结论都有标签与说明，未知值兜底', () => {
    expect(decisionMeta('scored')).toMatchObject({ label: '已评分', tagColor: 'green' })
    expect(decisionMeta('partial')).toMatchObject({ label: '部分评分', tagColor: 'orange' })
    expect(decisionMeta('unscorable')).toMatchObject({ label: '无法评分', tagColor: 'red' })
    expect(decisionMeta('not_model')).toMatchObject({ label: '非模型回复', tagColor: 'default' })
    expect(decisionMeta('weird')).toMatchObject({ label: 'weird', tagColor: 'default' })
    expect(decisionMeta(null)).toMatchObject({ label: '未知结果', tagColor: 'default' })
  })
})
