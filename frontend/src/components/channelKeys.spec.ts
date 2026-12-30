import { describe, expect, it } from 'vitest'
import {
  type ChannelKeyDraft,
  bindModelScopes,
  defaultKeyDraft,
  keyDraftErrors,
  keysPayload,
  nextKeyDraft,
  normaliseKeyDrafts,
  planModelDiscover,
  restrictKeyScope,
  sameUpstreamConfig,
  testableModels,
  validateKeysForSave
} from './channelKeys'

describe('渠道密钥草稿：默认值与回填', () => {
  it('默认密钥不预选协议（空串，保存前必须显式选择），初始覆盖全部模型', () => {
    const k = defaultKeyDraft()
    expect(k.uid).toMatch(/^key-draft-/)
    expect(k.name).toBe('默认密钥')
    expect(k.api_key).toBe('')
    expect(k.enabled).toBe(true)
    expect(k.priority).toBe(0)
    expect(k.protocol).toBe('')
    expect(k.models).toEqual([])
    expect(k.scope_explicit).toBe(false)
    expect(defaultKeyDraft('anthropic-messages').protocol).toBe('anthropic-messages')
  })

  it('新增密钥默认名称避开已有重名，协议优先预填已有显式协议，uid 不与旧密钥冲突', () => {
    const a: ChannelKeyDraft = { uid: 'u1', name: '密钥 1', api_key: '', enabled: true, priority: 0, protocol: 'anthropic-messages', models: [], scope_explicit: false }
    const b: ChannelKeyDraft = { uid: 'u2', name: '密钥 2', api_key: '', enabled: true, priority: 1, protocol: 'openai-responses', models: [], scope_explicit: false }
    const n = nextKeyDraft([a, b])
    expect(n.uid).not.toBe('u1')
    expect(n.uid).not.toBe('u2')
    expect(n.name).toBe('密钥 3')
    expect(n.priority).toBe(2)
    expect(n.api_key).toBe('')
    expect(n.enabled).toBe(true)
    expect(n.protocol).toBe('anthropic-messages')
    expect(n.models).toEqual([])
    expect(n.scope_explicit).toBe(false)
    // 前面有未选协议的空白草稿时，预填第一把已选协议；全空则留空要求显式选择
    expect(nextKeyDraft([{ name: 'a', protocol: '' }, { name: 'b', protocol: 'gemini-generateContent' }] as any).protocol).toBe('gemini-generateContent')
    expect(nextKeyDraft([]).protocol).toBe('')
  })

  it('回填永远清空明文并保留 id / 掩码 / 协议 / 冷却 / 模型范围，忽略旧免密字段', () => {
    const rows = normaliseKeyDrafts([
      {
        id: 17,
        name: '主',
        api_key: 'should-not-come-back',
        api_key_hint: 'sk-****abcd',
        no_auth: true,
        enabled: false,
        priority: 5,
        models: ['alpha'],
        protocol: ' anthropic-messages ',
        cooldown_ms: 4000
      }
    ])
    expect(rows.length).toBe(1)
    expect(rows[0].uid).toBe('key-17')
    expect(rows[0].id).toBe(17)
    expect(rows[0].api_key).toBe('')
    expect(rows[0].api_key_hint).toBe('sk-****abcd')
    expect(rows[0].enabled).toBe(false)
    expect(rows[0].priority).toBe(5)
    expect(rows[0].protocol).toBe('anthropic-messages')
    // 同时记下原协议，供 planModelDiscover 判断编辑中是否改过
    expect(rows[0].protocol_saved).toBe('anthropic-messages')
    expect(rows[0].cooldown_ms).toBe(4000)
    expect(rows[0].models).toEqual(['alpha'])
    expect(rows[0].scope_explicit).toBe(true)
    expect((rows[0] as any).no_auth).toBeUndefined()
  })

  it('回填空串/缺省协议保留为空串并由保存校验拦截（绝不视作跟随渠道）', () => {
    const empty = normaliseKeyDrafts([{ id: 4, name: '异常空协议', protocol: '' }])[0]
    expect(empty.protocol).toBe('')
    expect(empty.protocol_saved).toBe('')
    expect(validateKeysForSave([empty])).toContain('上游协议')
  })

  it('回填兼容缺省字段（旧数据/接口精简响应）：models 缺省按全部模型处理', () => {
    const rows = normaliseKeyDrafts([{ id: 3, name: '旧凭据', no_auth: true }])
    expect(rows[0].uid).toBe('key-3')
    expect(rows[0].enabled).toBe(true)
    expect(rows[0].priority).toBe(0)
    expect(rows[0].cooldown_ms).toBe(0)
    expect(rows[0].api_key_hint).toBe('')
    expect(rows[0].protocol).toBe('')
    expect(rows[0].models).toEqual([])
    expect(rows[0].scope_explicit).toBe(false)
    expect((rows[0] as any).no_auth).toBeUndefined()
  })

  it('空/非数组响应得到空表而不是抛错', () => {
    expect(normaliseKeyDrafts(null)).toEqual([])
    expect(normaliseKeyDrafts(undefined)).toEqual([])
    expect(normaliseKeyDrafts({} as any)).toEqual([])
  })
})

describe('模型范围归属：从上游获取添加的模型归所选密钥', () => {
  const key = (uid: string, id: number, models: string[]): ChannelKeyDraft => ({
    uid, id, name: uid, api_key: '', enabled: true, priority: 0, protocol: 'openai-chat', models, scope_explicit: models.length > 0
  })

  it('回填时把密钥 models 映射到模型列表行的 scope_uids', () => {
    const keys = [key('key-1', 1, ['alpha']), key('key-2', 2, ['beta']), key('key-3', 3, [])]
    const rows = bindModelScopes<{ public_name: string }>(
      [{ public_name: 'alpha' }, { public_name: 'beta' }, { public_name: 'gamma' }, { public_name: '' }],
      keys
    )
    expect(rows[0].scope_uids).toEqual(['key-1'])
    expect(rows[1].scope_uids).toEqual(['key-2'])
    // 全部模型密钥（models: []）不把行锁死到某个 uid
    expect(rows[2].scope_uids).toEqual([])
    expect(rows[3].scope_uids).toEqual([])
  })

  it('restrictKeyScope 只把指定密钥标记为显式范围', () => {
    const keys = [key('key-1', 1, []), key('key-2', 2, [])]
    const next = restrictKeyScope(keys, 1)
    expect(next[0].scope_explicit).toBe(false)
    expect(next[1].scope_explicit).toBe(true)
  })
})

describe('渠道密钥载荷（对齐后端 channelKeyPayload）', () => {
  it('显式提交 enabled / protocol / no_auth:false，models 按模型行归属生成', () => {
    const keys: ChannelKeyDraft[] = [
      {
        uid: 'key-8',
        id: 8,
        name: ' 主 ',
        api_key: '',
        api_key_hint: '****1234',
        enabled: true,
        priority: 2,
        protocol: ' anthropic-messages ',
        models: ['alpha'],
        scope_explicit: true,
        cooldown_ms: 1000
      },
      { uid: 'key-9', name: '备用', api_key: 'sk-new', enabled: false, priority: 0, protocol: 'openai-responses', models: [], scope_explicit: false }
    ]
    const rows = [
      { public_name: 'alpha', scope_uids: ['key-8'] },
      { public_name: ' beta ', scope_uids: ['key-8'] },
      { public_name: 'alpha', scope_uids: ['key-8'] },
      { public_name: 'gamma', scope_uids: ['key-9'] }
    ]
    const p = keysPayload(keys, rows)
    expect(p[0].id).toBe(8)
    expect(p[0].name).toBe('主')
    expect(p[0].api_key).toBe('')
    expect(p[0].no_auth).toBe(false)
    expect(p[0].enabled).toBe(true)
    expect(p[0].priority).toBe(2)
    expect(p[0].models).toEqual(['alpha', 'beta'])
    expect(p[0].protocol).toBe('anthropic-messages')
    expect(p[1].id).toBe(0)
    expect(p[1].api_key).toBe('sk-new')
    expect(p[1].no_auth).toBe(false)
    expect(p[1].enabled).toBe(false)
    // 未限定范围的密钥提交 []（全部模型，包括以后新增的）
    expect(p[1].models).toEqual([])
    expect(p[1].protocol).toBe('openai-responses')
  })

  it('行改名/删除后 models 自动跟随；不再引用已删除的模型', () => {
    const keys: ChannelKeyDraft[] = [
      { uid: 'key-1', name: 'a', api_key: '', enabled: true, priority: 0, protocol: 'openai-chat', models: ['alpha'], scope_explicit: true }
    ]
    const renamed = keysPayload(keys, [{ public_name: 'alpha-2', scope_uids: ['key-1'] }])
    expect(renamed[0].models).toEqual(['alpha-2'])
    const deleted = keysPayload(keys, [])
    expect(deleted[0].models).toEqual([])
  })

  it('旧草稿残留 no_auth 仍强制 false；未显式限定的草稿即使残留 models 也提交 []', () => {
    const p = keysPayload([
      {
        uid: 'u1',
        id: 1,
        name: 'a',
        api_key: '',
        api_key_hint: 'x',
        enabled: true,
        priority: 0,
        protocol: 'openai-chat',
        models: ['已删除模型'],
        scope_explicit: false,
        no_auth: true
      } as any
    ])
    expect(p[0].no_auth).toBe(false)
    expect(p[0].models).toEqual([])
  })
})

describe('渠道密钥校验', () => {
  const base = (): ChannelKeyDraft => ({
    uid: 'u-base',
    name: '主',
    api_key: '',
    api_key_hint: 'sk-****abcd',
    enabled: true,
    priority: 0,
    protocol: 'openai-chat',
    models: [],
    scope_explicit: false
  })

  it('已保存密钥留空 api_key 保持原密文（合法）', () => {
    expect(validateKeysForSave([{ ...base(), id: 1 }])).toBe(null)
  })

  it('新建密钥空 api_key → 明确报错（不再提供免密选项）', () => {
    const err = validateKeysForSave([{ ...base(), name: '新', api_key: '', api_key_hint: '' }])
    expect(err).toContain('API Key')
  })

  it('旧免密凭据没有掩码时也必须补填 API Key 才能保存', () => {
    const err = validateKeysForSave([{ ...base(), id: 9, name: '旧免密', api_key: '', api_key_hint: '' }])
    expect(err).toContain('API Key')
    expect(
      validateKeysForSave([{ ...base(), id: 9, name: '旧免密', api_key: 'sk-new', api_key_hint: '' }])
    ).toBe(null)
  })

  it('显式模型范围的密钥在模型行被全部删除/改走后拦住保存，不提交空数组', () => {
    const keys = [
      { ...base(), id: 1, name: 'a', models: ['alpha'], scope_explicit: true },
      { ...base(), id: 2, uid: 'u-b', name: 'b', api_key_hint: 'sk-****b', models: ['beta'], scope_explicit: true }
    ]
    expect(validateKeysForSave(keys, [{ public_name: 'alpha', scope_uids: ['u-base'] }, { public_name: 'beta', scope_uids: ['u-b'] }])).toBe(null)
    expect(validateKeysForSave(keys, [{ public_name: 'beta', scope_uids: ['u-b'] }])).toContain('模型范围为空')
    // 不传 rows 时保持旧行为（仅做逐行校验），避免与范围检查耦合
    expect(validateKeysForSave(keys)).toBe(null)
  })

  it('未限定范围的密钥（models 为空）不受空范围拦截', () => {
    expect(validateKeysForSave([{ ...base(), id: 1 }], [])).toBe(null)
  })

  it('name 1..64：空、65 字报错，64 字通过；重复报错', () => {
    expect(keyDraftErrors([{ ...base(), name: '  ' }])[0]).toContain('名称')
    expect(keyDraftErrors([{ ...base(), name: 'x'.repeat(65) }])[0]).toContain('64')
    expect(keyDraftErrors([{ ...base(), name: 'x'.repeat(64) }])[0]).toBe('')
    const dup = [
      { ...base(), name: '同名' },
      { ...base(), name: ' 同名 ' }
    ]
    expect(keyDraftErrors(dup)[0]).toContain('重复')
  })

  it('priority 0..9999 且必须为整数', () => {
    expect(keyDraftErrors([{ ...base(), priority: 0 }])[0]).toBe('')
    expect(keyDraftErrors([{ ...base(), priority: 9999 }])[0]).toBe('')
    expect(keyDraftErrors([{ ...base(), priority: -1 }])[0]).toContain('9999')
    expect(keyDraftErrors([{ ...base(), priority: 10000 }])[0]).toContain('9999')
    expect(keyDraftErrors([{ ...base(), priority: 1.5 }])[0]).toContain('整数')
  })

  it('至少保留一把启用的密钥', () => {
    const err = validateKeysForSave([
      { ...base(), id: 1, name: 'a', enabled: false },
      { ...base(), id: 2, name: 'b', enabled: false }
    ])
    expect(err).toContain('至少保留一把启用')
  })

  it('至少一把密钥', () => {
    expect(validateKeysForSave([])).toContain('至少需要一把')
  })

  it('上游协议必填：空串/纯空格报错，未知协议报错，全部已知协议放行', () => {
    expect(keyDraftErrors([{ ...base(), protocol: '' }])[0]).toContain('请选择上游协议')
    expect(keyDraftErrors([{ ...base(), protocol: '   ' }])[0]).toContain('请选择上游协议')
    expect(keyDraftErrors([{ ...base(), protocol: ' openai-chat ' }])[0]).toBe('')
    for (const protocol of [
      'openai-chat',
      'openai-responses',
      'anthropic-messages',
      'gemini-generateContent',
      'openai-embeddings',
      'custom'
    ]) {
      expect(keyDraftErrors([{ ...base(), protocol }])[0]).toBe('')
    }
    const err = keyDraftErrors([{ ...base(), protocol: 'unknown-proto' }])[0]
    expect(err).toContain('不支持')
    expect(err).toContain('unknown-proto')
  })
})

describe('模型探测凭据选择（GET 已保存 / POST 表单）', () => {
  const cfg = { base_url: 'https://up.example/v1', proxy_id: 4 }

  it('已保存渠道+连接参数未改+已保存凭据留空+协议未改 → GET ?key_id=', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { id: 33, name: '主', api_key: '', api_key_hint: 'sk-****', protocol: 'openai-chat', protocol_saved: 'openai-chat' }
    })
    expect(p.kind).toBe('saved')
    expect(p.keyId).toBe(33)
  })

  it('密钥协议未改（非 openai-chat 也一样）走 GET 保存值', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { id: 33, api_key: '', api_key_hint: 'sk-****', protocol: 'anthropic-messages', protocol_saved: 'anthropic-messages' }
    })
    expect(p.kind).toBe('saved')
    expect(p.keyId).toBe(33)
  })

  it('密钥协议改了且没有明文：即使地址/代理未改也不能 GET 旧保存值，提示先保存或重填', () => {
    const changed = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { id: 33, api_key: '', api_key_hint: 'sk-****', protocol: 'anthropic-messages', protocol_saved: 'openai-chat' }
    })
    expect(changed.kind).toBe('error')
    expect(changed.message).toContain('先保存')
    expect(changed.message).toContain('API Key')

    const cleared = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { id: 33, api_key: '', api_key_hint: 'sk-****', protocol: '', protocol_saved: 'anthropic-messages' }
    })
    expect(cleared.kind).toBe('error')
  })

  it('密钥协议为空或非法时探测直接报错，绝不拿渠道或默认协议探测', () => {
    const empty = planModelDiscover({
      config: cfg,
      key: { name: '空协议', api_key: 'sk-new', protocol: '' }
    })
    expect(empty.kind).toBe('error')
    expect(empty.message).toContain('上游协议')
  })

  it('协议改了但填了新明文 → POST 只用所选密钥自己的协议', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: {
        id: 33,
        api_key: 'sk-new',
        api_key_hint: 'sk-****',
        protocol: 'anthropic-messages',
        protocol_saved: 'openai-chat'
      }
    })
    expect(p.kind).toBe('post')
    expect(p.payload?.api_key).toBe('sk-new')
    expect(p.payload?.protocol).toBe('anthropic-messages')
  })

  it('POST 临时探测严格使用密钥自身协议（即使与旧渠道协议不同）', () => {
    const gem = planModelDiscover({
      config: cfg,
      key: { name: 'Gemini 密钥', api_key: 'sk-new', protocol: 'gemini-generateContent' }
    })
    expect(gem.kind).toBe('post')
    expect(gem.payload?.protocol).toBe('gemini-generateContent')

    const ant = planModelDiscover({
      config: cfg,
      key: { name: 'Anthropic 密钥', api_key: 'sk-new', protocol: ' anthropic-messages ' }
    })
    expect(ant.kind).toBe('post')
    expect(ant.payload?.protocol).toBe('anthropic-messages')
  })

  it('旧免密凭据没有掩码且未填新 API Key 时不能探测', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { id: 33, api_key: '', api_key_hint: '', protocol: 'openai-chat', protocol_saved: 'openai-chat' }
    })
    expect(p.kind).toBe('error')
    expect(p.message).toContain('API Key')
  })

  it('同一情形但表单里填了新 API Key → POST 用新明文与密钥协议', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { id: 33, name: '主', api_key: 'sk-new', api_key_hint: 'sk-****', protocol: 'openai-chat' }
    })
    expect(p.kind).toBe('post')
    expect(p.payload?.api_key).toBe('sk-new')
    expect(p.payload?.protocol).toBe('openai-chat')
    expect(p.payload?.base_url).toBe('https://up.example/v1')
    expect(p.payload?.proxy_id).toBe(4)
  })

  it('已保存渠道但改了地址/代理：已保存普通密钥没明文 → 报错，不能空 key 发 POST', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: false,
      config: cfg,
      key: { id: 33, name: '主', api_key: '', api_key_hint: 'sk-****', protocol: 'openai-chat' }
    })
    expect(p.kind).toBe('error')
    expect(p.message).toContain('API Key')
  })

  it('已保存渠道改了连接参数，但填了新 API Key → POST 新明文', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: false,
      config: cfg,
      key: { id: 33, name: '主', api_key: 'sk-new', api_key_hint: 'sk-****', protocol: 'openai-chat' }
    })
    expect(p.kind).toBe('post')
    expect(p.payload?.api_key).toBe('sk-new')
  })

  it('新建渠道的新密钥：填了 key 走 POST；空 key 报错；未选协议报错', () => {
    const typed = planModelDiscover({
      config: cfg,
      key: { name: '新', api_key: 'sk-new', protocol: 'openai-responses' }
    })
    expect(typed.kind).toBe('post')
    expect(typed.payload?.api_key).toBe('sk-new')
    expect(typed.payload?.protocol).toBe('openai-responses')

    const empty = planModelDiscover({ config: cfg, key: { name: '新', api_key: '', protocol: 'openai-chat' } })
    expect(empty.kind).toBe('error')
    expect(empty.message).toContain('API Key')

    const noProtocol = planModelDiscover({ config: cfg, key: { name: '新', api_key: 'sk-new', protocol: '' } })
    expect(noProtocol.kind).toBe('error')
    expect(noProtocol.message).toContain('上游协议')
  })

  it('已保存渠道+未改配置，但选中的是还没保存的新增密钥 → POST 不会误用旧 key_id', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { name: '新增', api_key: 'sk-new', protocol: 'anthropic-messages' }
    })
    expect(p.kind).toBe('post')
    expect(p.payload?.api_key).toBe('sk-new')
    expect(p.payload?.protocol).toBe('anthropic-messages')
  })

  it('地址为空 / 未选密钥 都报错', () => {
    expect(planModelDiscover({ key: null, config: cfg }).kind).toBe('error')
    expect(planModelDiscover({ config: { ...cfg, base_url: '  ' }, key: { name: 'a', api_key: 'x', protocol: 'openai-chat' } }).kind).toBe('error')
  })
})

describe('表单连接参数是否与已保存一致', () => {
  it('忽略首尾空白与末尾斜杠；地址或代理变了就不一致（sameUpstreamConfig）', () => {
    const saved = { base_url: ' https://up.example/v1/ ', proxy_id: 2 }
    expect(sameUpstreamConfig({ base_url: 'https://up.example/v1', proxy_id: 2 }, saved)).toBe(true)
    expect(sameUpstreamConfig({ base_url: 'https://up.example/v2', proxy_id: 2 }, saved)).toBe(false)
    expect(sameUpstreamConfig({ base_url: 'https://up.example/v1', proxy_id: 0 }, saved)).toBe(false)
    expect(sameUpstreamConfig({ base_url: 'https://up.example/v1', proxy_id: undefined }, { base_url: 'https://up.example/v1', proxy_id: 0 })).toBe(true)
  })
})

describe('连通性测试可选模型', () => {
  const keys: Partial<ChannelKeyDraft>[] = [
    { id: 1, name: 'a', api_key: '', enabled: true, priority: 0, models: ['alpha'] },
    { id: 2, name: 'b', api_key: '', enabled: true, priority: 1, models: ['beta'] },
    { id: 3, name: 'c', api_key: '', enabled: false, priority: 2, models: ['gamma'] },
    { id: 4, name: 'all', api_key: '', enabled: true, priority: 3, models: [] }
  ]

  it('指定密钥只返回该密钥模型范围内的模型（models 为空 = 全部）', () => {
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 1)).toEqual(['alpha'])
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 2)).toEqual(['beta'])
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 4)).toEqual(['alpha', 'beta', 'gamma'])
  })

  it('显式选中的停用凭据仍可测，但只列它的范围', () => {
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 3)).toEqual(['gamma'])
  })

  it('自动（keyId=0）返回至少被一把启用密钥覆盖的模型', () => {
    // gamma 只被停用密钥 c 覆盖、且没有全部模型密钥：自动模式不会选到它
    expect(testableModels(['alpha', 'beta', 'gamma'], keys.filter((k) => k.id !== 4), 0)).toEqual(['alpha', 'beta'])
    // 全部模型密钥在时覆盖全部
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 0)).toEqual(['alpha', 'beta', 'gamma'])
    expect(testableModels(['alpha', 'beta', 'gamma'], [{ id: 9, name: 'all', enabled: true, models: [] }], 0)).toEqual(['alpha', 'beta', 'gamma'])
  })

  it('未知 keyId 或没有任何可用启用凭据时无可测模型', () => {
    expect(testableModels(['alpha'], keys, 999)).toEqual([])
    expect(testableModels(['alpha'], keys.filter((k) => !k.enabled), 0)).toEqual([])
  })

  it('保持白名单顺序并去重', () => {
    expect(testableModels(['beta', 'alpha', 'beta'], [{ id: 9, name: 'x', api_key: '', enabled: true, priority: 0, models: [] }], 9)).toEqual(['beta', 'alpha'])
  })
})
