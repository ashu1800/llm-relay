import { describe, expect, it } from 'vitest'
import {
  defaultKeyDraft,
  keyDraftErrors,
  keysPayload,
  nextKeyDraft,
  normaliseKeyDrafts,
  planModelDiscover,
  sameUpstreamConfig,
  testableModels,
  validateKeysForSave
} from './channelKeys'

describe('渠道密钥草稿：默认值与回填', () => {
  it('默认密钥不预选免密，协议默认未选（空串，保存前必须显式选择）', () => {
    const k = defaultKeyDraft()
    expect(k.name).toBe('默认密钥')
    expect(k.api_key).toBe('')
    expect(k.no_auth).toBe(false)
    expect(k.enabled).toBe(true)
    expect(k.models).toEqual([])
    expect(k.protocol).toBe('')
    expect(defaultKeyDraft('anthropic-messages').protocol).toBe('anthropic-messages')
  })

  it('新增密钥默认名称避开已有重名，协议优先预填已有显式协议而不是留「跟随渠道」', () => {
    const n = nextKeyDraft([
      { name: '密钥 1', api_key: '', enabled: true, priority: 0, models: [], protocol: 'anthropic-messages' },
      { name: '密钥 2', api_key: '', enabled: true, priority: 1, models: [], protocol: 'openai-responses' }
    ])
    expect(n.name).toBe('密钥 3')
    expect(n.priority).toBe(2)
    expect(n.no_auth).toBe(false)
    expect(n.models).toEqual([])
    expect(n.protocol).toBe('anthropic-messages')
    // 前面有未选协议的空白草稿时，预填第一把已选协议；全空则留空要求显式选择
    expect(nextKeyDraft([{ name: 'a', protocol: '' }, { name: 'b', protocol: 'gemini-generateContent' }] as any).protocol).toBe('gemini-generateContent')
    expect(nextKeyDraft([]).protocol).toBe('')
  })

  it('回填永远清空明文并保留 id / 掩码 / 范围 / 协议 / 冷却', () => {
    const rows = normaliseKeyDrafts([
      {
        id: 17,
        name: '主',
        api_key: 'should-not-come-back',
        api_key_hint: 'sk-****abcd',
        no_auth: false,
        enabled: false,
        priority: 5,
        models: ['alpha'],
        protocol: ' anthropic-messages ',
        cooldown_ms: 4000
      }
    ])
    expect(rows.length).toBe(1)
    expect(rows[0].id).toBe(17)
    expect(rows[0].api_key).toBe('')
    expect(rows[0].api_key_hint).toBe('sk-****abcd')
    expect(rows[0].enabled).toBe(false)
    expect(rows[0].priority).toBe(5)
    expect(rows[0].models).toEqual(['alpha'])
    expect(rows[0].protocol).toBe('anthropic-messages')
    // 同时记下原协议，供 planModelDiscover 判断编辑中是否改过
    expect(rows[0].protocol_saved).toBe('anthropic-messages')
    expect(rows[0].cooldown_ms).toBe(4000)
  })

  it('回填空串/缺省协议保留为空串并由保存校验拦截（绝不视作跟随渠道）', () => {
    const empty = normaliseKeyDrafts([{ id: 4, name: '异常空协议', protocol: '' }])[0]
    expect(empty.protocol).toBe('')
    expect(empty.protocol_saved).toBe('')
    expect(validateKeysForSave([empty], [])).toContain('上游协议')
  })

  it('回填兼容缺省字段（旧数据/接口精简响应）', () => {
    const rows = normaliseKeyDrafts([{ id: 3, name: '免密', no_auth: true }])
    expect(rows[0].enabled).toBe(true)
    expect(rows[0].priority).toBe(0)
    expect(rows[0].models).toEqual([])
    expect(rows[0].cooldown_ms).toBe(0)
    expect(rows[0].api_key_hint).toBe('')
    expect(rows[0].protocol).toBe('')
  })

  it('空/非数组响应得到空表而不是抛错', () => {
    expect(normaliseKeyDrafts(null)).toEqual([])
    expect(normaliseKeyDrafts(undefined)).toEqual([])
    expect(normaliseKeyDrafts({} as any)).toEqual([])
  })
})

describe('渠道密钥载荷（对齐后端 channelKeyPayload）', () => {
  it('显式提交 no_auth / enabled / models / protocol，已保存密钥留空 api_key', () => {
    const p = keysPayload([
      {
        id: 8,
        name: ' 主 ',
        api_key: '',
        api_key_hint: '****1234',
        no_auth: false,
        enabled: true,
        priority: 2,
        models: ['alpha'],
        protocol: ' anthropic-messages ',
        cooldown_ms: 1000
      },
      { name: '备用', api_key: '', no_auth: true, enabled: false, priority: 0, models: [], protocol: 'openai-responses' }
    ])
    expect(p[0].id).toBe(8)
    expect(p[0].name).toBe('主')
    expect(p[0].api_key).toBe('')
    expect(p[0].no_auth).toBe(false)
    expect(p[0].enabled).toBe(true)
    expect(p[0].priority).toBe(2)
    expect(p[0].models).toEqual(['alpha'])
    expect(p[0].protocol).toBe('anthropic-messages')
    expect(p[1].id).toBe(0)
    expect(p[1].no_auth).toBe(true)
    expect(p[1].enabled).toBe(false)
    expect(p[1].models).toEqual([])
    expect(p[1].protocol).toBe('openai-responses')
  })

  it('已保存密钥的 models 为 null 时不能自动转成全部模型', () => {
    const rows = normaliseKeyDrafts([{ id: 3, name: '受限', no_auth: true, protocol: 'openai-chat', models: null }])
    expect(validateKeysForSave(rows, ['alpha'])).toContain('模型范围')
    expect(testableModels(['alpha'], rows, 3)).toEqual([])
  })

  it('接口 models 缺失与 null 一样标记失效，不扩权为全部模型', () => {
    const rows = normaliseKeyDrafts([{ id: 3, name: '缺省', no_auth: true, protocol: 'openai-chat' }])
    expect(rows[0].models).toEqual([])
    expect(rows[0].modelsInvalid).toBe(true)
    expect(validateKeysForSave(rows, ['alpha'])).toContain('模型范围')
    expect(testableModels(['alpha'], rows, 3)).toEqual([])
  })

  it('不静默过滤不在白名单的模型范围（避免收窄成 [] = 全部）', () => {
    const p = keysPayload([
      { id: 1, name: 'a', api_key: '', api_key_hint: 'x', enabled: true, priority: 0, models: ['已删除模型'], protocol: 'openai-chat' }
    ])
    expect(p[0].models).toEqual(['已删除模型'])
  })
})

describe('渠道密钥校验', () => {
  const base = () => ({
    name: '主',
    api_key: '',
    api_key_hint: 'sk-****abcd',
    enabled: true,
    priority: 0,
    models: [] as string[],
    protocol: 'openai-chat'
  })

  it('已保存密钥留空 api_key 保持原密文（合法）', () => {
    expect(validateKeysForSave([{ ...base(), id: 1 }], ['alpha'])).toBe(null)
  })

  it('新建密钥空 api_key 且未选免密 → 明确报错', () => {
    const err = validateKeysForSave([{ name: '新', api_key: '', no_auth: false, enabled: true, priority: 0, models: [], protocol: 'openai-chat' }], ['alpha'])
    expect(err).toContain('免密')
  })

  it('新建密钥显式 no_auth:true 时合法；免密与 API Key 不能同时填', () => {
    expect(
      validateKeysForSave([{ name: '免密', api_key: '', no_auth: true, enabled: true, priority: 0, models: [], protocol: 'openai-chat' }], ['alpha'])
    ).toBe(null)
    const err = validateKeysForSave(
      [{ name: '免密', api_key: 'sk-x', no_auth: true, enabled: true, priority: 0, models: [], protocol: 'openai-chat' }],
      ['alpha']
    )
    expect(err).toContain('不能再填写 API Key')
  })

  it('name 1..64：空、65 字报错，64 字通过；重复报错', () => {
    expect(keyDraftErrors([{ ...base(), name: '  ' }], ['alpha'])[0]).toContain('名称')
    expect(keyDraftErrors([{ ...base(), name: 'x'.repeat(65) }], ['alpha'])[0]).toContain('64')
    expect(keyDraftErrors([{ ...base(), name: 'x'.repeat(64) }], ['alpha'])[0]).toBe('')
    const dup = [
      { ...base(), name: '同名' },
      { ...base(), name: ' 同名 ' }
    ]
    expect(keyDraftErrors(dup, ['alpha'])[0]).toContain('重复')
  })

  it('priority 0..9999 且必须为整数', () => {
    expect(keyDraftErrors([{ ...base(), priority: 0 }], ['alpha'])[0]).toBe('')
    expect(keyDraftErrors([{ ...base(), priority: 9999 }], ['alpha'])[0]).toBe('')
    expect(keyDraftErrors([{ ...base(), priority: -1 }], ['alpha'])[0]).toContain('9999')
    expect(keyDraftErrors([{ ...base(), priority: 10000 }], ['alpha'])[0]).toContain('9999')
    expect(keyDraftErrors([{ ...base(), priority: 1.5 }], ['alpha'])[0]).toContain('整数')
  })

  it('模型范围引用了不在白名单的模型 → 报错而不是静默放开为全部', () => {
    const err = validateKeysForSave([{ ...base(), id: 2, models: ['gone'] }], ['alpha'])
    expect(err).toContain('不在白名单')
    expect(err).toContain('gone')
  })

  it('至少保留一把启用的密钥', () => {
    const err = validateKeysForSave(
      [
        { ...base(), id: 1, name: 'a', enabled: false },
        { ...base(), id: 2, name: 'b', enabled: false }
      ],
      ['alpha']
    )
    expect(err).toContain('至少保留一把启用')
  })

  it('至少一把密钥', () => {
    expect(validateKeysForSave([], ['alpha'])).toContain('至少需要一把')
  })

  it('上游协议必填：空串/纯空格报错，未知协议报错，全部已知协议放行', () => {
    expect(keyDraftErrors([{ ...base(), protocol: '' }], ['alpha'])[0]).toContain('请选择上游协议')
    expect(keyDraftErrors([{ ...base(), protocol: '   ' }], ['alpha'])[0]).toContain('请选择上游协议')
    expect(keyDraftErrors([{ ...base(), protocol: ' openai-chat ' }], ['alpha'])[0]).toBe('')
    for (const protocol of [
      'openai-chat',
      'openai-responses',
      'anthropic-messages',
      'gemini-generateContent',
      'openai-embeddings',
      'custom'
    ]) {
      expect(keyDraftErrors([{ ...base(), protocol }], ['alpha'])[0]).toBe('')
    }
    const err = keyDraftErrors([{ ...base(), protocol: 'unknown-proto' }], ['alpha'])[0]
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
      key: { id: 33, name: '主', api_key: '', api_key_hint: 'sk-****', no_auth: false, protocol: 'openai-chat', protocol_saved: 'openai-chat' }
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

  it('POST 临时探测严格使用密钥自身协议（即使与模板或旧渠道协议不同）', () => {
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

  it('免密密钥协议改了仍可临时 POST（无需明文），且用密钥自身协议', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: {
        id: 33,
        api_key: '',
        api_key_hint: '',
        no_auth: true,
        protocol: 'anthropic-messages',
        protocol_saved: 'openai-chat'
      }
    })
    expect(p.kind).toBe('post')
    expect(p.payload?.api_key).toBe('')
    expect(p.payload?.protocol).toBe('anthropic-messages')
  })

  it('切换免密时不发送保存过的凭据，取消免密后须输入新密钥', () => {
    const args = { channelId: 12, matchSaved: true, config: cfg }
    const noAuth = planModelDiscover({ ...args, key: { id: 33, api_key_hint: 'sk-****', no_auth: true, protocol: 'openai-chat' } })
    expect(noAuth.kind).toBe('post')
    expect(noAuth.payload?.api_key).toBe('')
    expect(planModelDiscover({ ...args, key: { id: 33, no_auth: false, protocol: 'openai-chat' } }).kind).toBe('error')
  })

  it('同一情形但表单里填了新 API Key → POST 用新明文与密钥协议', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { id: 33, name: '主', api_key: 'sk-new', api_key_hint: 'sk-****', no_auth: false, protocol: 'openai-chat' }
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
      key: { id: 33, name: '主', api_key: '', api_key_hint: 'sk-****', no_auth: false, protocol: 'openai-chat' }
    })
    expect(p.kind).toBe('error')
    expect(p.message).toContain('API Key')
  })

  it('已保存渠道改了连接参数，但密钥是免密 → POST（api_key 为空）', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: false,
      config: cfg,
      key: { id: 33, name: '免密', api_key: '', api_key_hint: '', no_auth: true, protocol: 'openai-chat' }
    })
    expect(p.kind).toBe('post')
    expect(p.payload?.api_key).toBe('')
  })

  it('新建渠道的新密钥：填了 key 或显式免密走 POST；空 key 未选免密报错；未选协议报错', () => {
    const typed = planModelDiscover({
      config: cfg,
      key: { name: '新', api_key: 'sk-new', no_auth: false, protocol: 'openai-responses' }
    })
    expect(typed.kind).toBe('post')
    expect(typed.payload?.api_key).toBe('sk-new')
    expect(typed.payload?.protocol).toBe('openai-responses')

    const noAuth = planModelDiscover({ config: cfg, key: { name: '免密', api_key: '', no_auth: true, protocol: 'openai-chat' } })
    expect(noAuth.kind).toBe('post')
    expect(noAuth.payload?.api_key).toBe('')

    const empty = planModelDiscover({ config: cfg, key: { name: '新', api_key: '', no_auth: false, protocol: 'openai-chat' } })
    expect(empty.kind).toBe('error')
    expect(empty.message).toContain('免密')
  })

  it('已保存渠道+未改配置，但选中的是还没保存的新增密钥 → POST 不会误用旧 key_id', () => {
    const p = planModelDiscover({
      channelId: 12,
      matchSaved: true,
      config: cfg,
      key: { name: '新增', api_key: 'sk-new', no_auth: false, protocol: 'anthropic-messages' }
    })
    expect(p.kind).toBe('post')
    expect(p.payload?.api_key).toBe('sk-new')
    expect(p.payload?.protocol).toBe('anthropic-messages')
  })

  it('地址为空 / 未选密钥 / 免密又填 key 都报错', () => {
    expect(planModelDiscover({ key: null, config: cfg }).kind).toBe('error')
    expect(planModelDiscover({ config: { ...cfg, base_url: '  ' }, key: { name: 'a', api_key: 'x', no_auth: false, protocol: 'openai-chat' } }).kind).toBe('error')
    const both = planModelDiscover({ config: cfg, key: { name: 'a', api_key: 'x', no_auth: true, protocol: 'openai-chat' } })
    expect(both.kind).toBe('error')
    expect(both.message).toContain('免密')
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

describe('连通性测试按凭据收窄可选模型', () => {
  const keys = [
    { id: 1, name: 'a', api_key: '', enabled: true, priority: 0, models: ['alpha'] },
    { id: 2, name: 'b', api_key: '', enabled: true, priority: 1, models: ['beta', 'alpha'] },
    { id: 3, name: 'c', api_key: '', enabled: false, priority: 2, models: [] },
    { id: 4, name: 'all', api_key: '', enabled: true, priority: 3, models: [] }
  ]

  it('指定密钥只在其 models 范围内（空 = 该渠道全部启用模型）', () => {
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 1)).toEqual(['alpha'])
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 2)).toEqual(['alpha', 'beta'])
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 4)).toEqual(['alpha', 'beta', 'gamma'])
    expect(testableModels(['alpha', 'beta'], keys, 3)).toEqual(['alpha', 'beta'])
  })

  it('显式选中的停用凭据仍可测（与后端 pickTestBinding 一致）', () => {
    expect(testableModels(['alpha', 'beta'], keys, 3)).toEqual(['alpha', 'beta'])
  })

  it('自动（keyId=0）只取启用密钥范围并集；有任意一把全部模型则为全部', () => {
    expect(testableModels(['alpha', 'beta', 'gamma'], keys, 0)).toEqual(['alpha', 'beta', 'gamma'])
    const noAll = keys.filter((k) => k.id !== 4)
    expect(testableModels(['alpha', 'beta', 'gamma'], noAll, 0)).toEqual(['alpha', 'beta'])
  })

  it('未知 keyId 或没有任何可用启用凭据时无可测模型', () => {
    expect(testableModels(['alpha'], keys, 999)).toEqual([])
    expect(testableModels(['alpha'], keys.filter((k) => !k.enabled), 0)).toEqual([])
  })

  it('保持白名单顺序并去重', () => {
    expect(testableModels(['beta', 'alpha', 'beta'], [{ id: 9, name: 'x', api_key: '', enabled: true, priority: 0, models: [] }], 9)).toEqual(['beta', 'alpha'])
  })

  it('models 缺失或失效的凭据不贡献范围，也不能被当作全部模型', () => {
    expect(
      testableModels(
        ['alpha', 'beta'],
        [{ id: 7, name: '缺省', api_key: '', enabled: true, priority: 0, models: undefined as any }],
        7
      )
    ).toEqual([])
    expect(
      testableModels(
        ['alpha', 'beta'],
        [
          { id: 1, name: '限定', api_key: '', enabled: true, priority: 0, models: ['alpha'] },
          { id: 2, name: '缺省', api_key: '', enabled: true, priority: 1, models: undefined as any }
        ],
        0
      )
    ).toEqual(['alpha'])
    expect(
      testableModels(
        ['alpha'],
        [{ id: 3, name: '失效', api_key: '', enabled: true, priority: 0, models: [], modelsInvalid: true }],
        0
      )
    ).toEqual([])
  })
})
