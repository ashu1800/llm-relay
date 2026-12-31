import { afterEach, describe, expect, it, vi } from 'vitest'
import { createApp, defineComponent, h, nextTick, type App, type PropType } from 'vue'
import { createMemoryHistory, createRouter, RouterView } from 'vue-router'
import { Alert, Button, Spin, Tag } from 'ant-design-vue'
import FingerprintView from './FingerprintView.vue'
import { fmtTime } from '@/utils/fmtTime'

const channels = [
  {
    id: 1, name: '向量渠道', enabled: true, models: ['embed'],
    keys: [{ id: 10, name: '向量凭据', protocol: 'openai-embeddings', enabled: true, models: [] }]
  },
  {
    id: 2, name: '文本渠道', enabled: true, models: ['alpha', 'beta'],
    keys: [
      { id: 21, name: '停用凭据', protocol: 'anthropic-messages', enabled: false, models: ['stopped-only'] },
      { id: 22, name: '文本凭据', protocol: 'openai-chat', enabled: true, models: ['alpha', 'beta'] },
      { id: 23, name: '向量凭据', protocol: 'openai-embeddings', enabled: true, models: [] }
    ]
  }
]
const bindings = [
  { public_name: 'alpha', enabled: true },
  { public_name: 'beta', enabled: true },
  { public_name: 'stopped-only', enabled: true },
  { public_name: 'disabled-binding', enabled: false }
]
const partial = {
  channel_id: 2, key_id: 22, protocol: 'openai-chat', model: 'alpha', upstream_model: 'alpha-upstream',
  reference_built_at: '2026-12-01T02:03:04Z', decision: 'partial', used_samples: 2,
  samples: [
    { expected_count: 300, parsed_numbers: 300, accepted: true },
    { expected_count: 310, parsed_numbers: 120, accepted: false, error: '有效数字不足' },
    { expected_count: 305, parsed_numbers: 305, accepted: true }
  ],
  candidates: [{ model: 'model-one', display_name: '候选甲', score: 1.23456, probability: null }]
}

function json(body: unknown) {
  return new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } })
}

function pendingResponse() {
  let resolve!: (r: Response) => void
  const promise = new Promise<Response>((done) => { resolve = done })
  return { promise, resolve }
}

type Option = { value: string | number; label: string }

// 原生下拉框保留 v-model 交互，测试可通过 DOM 选择，免去弹层动画和虚拟列表。
const TestSelect = defineComponent({
  props: {
    value: [String, Number],
    options: { type: Array as PropType<Option[]>, required: true }
  },
  emits: ['update:value'],
  setup(props, { emit }) {
    return () => h('select', {
      value: props.value,
      onChange: (event: Event) => emit('update:value', (event.target as HTMLSelectElement).value)
    }, props.options.map(o => h('option', { value: o.value }, o.label)))
  }
})

let app: App | undefined
afterEach(() => {
  app?.unmount()
  app = undefined
  vi.unstubAllGlobals()
  document.body.replaceChildren()
})

async function openPage(overrides: (path: string, init?: RequestInit) => Promise<Response> | undefined = () => undefined) {
  const fetchMock = vi.fn((path: string, init?: RequestInit) => {
    const custom = overrides(path, init)
    if (custom) return custom
    if (path.endsWith('/channels')) return Promise.resolve(json({ items: channels }))
    if (path.endsWith('/2/models')) return Promise.resolve(json({ items: bindings }))
    throw new Error('意外的测试请求 ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/console/fingerprint', component: FingerprintView },
      { path: '/console/channels', component: defineComponent(() => () => h('div')) }
    ]
  })
  await router.push('/console/fingerprint')
  const root = document.createElement('div')
  document.body.appendChild(root)
  app = createApp(RouterView)
  app.use(router).use(Alert).use(Button).use(Spin).use(Tag)
  app.component('ASelect', TestSelect)
  app.mount(root)

  const select = (id: string) => root.querySelector<HTMLSelectElement>('#fp-' + id)!
  const choose = (id: string, value: string) => {
    const element = select(id)
    element.value = value
    element.dispatchEvent(new Event('change', { bubbles: true }))
  }
  const start = () => root.querySelector<HTMLButtonElement>('.fp-actions button')!
  await vi.waitFor(() => expect(select('model')?.value).toBe('alpha'))
  return { root, router, fetchMock, select, choose, start }
}

describe('指纹检测页面', () => {
  it('进入页面默认选择启用的文本凭据和范围内的模型', async () => {
    const { select, root, fetchMock } = await openPage()
    expect(select('channel').value).toBe('2')
    expect(select('key').value).toBe('22')
    expect(Array.from(select('key').options, o => o.value)).toEqual(['22', '21'])
    expect(Array.from(select('model').options, o => o.value)).toEqual(['alpha', 'beta'])
    expect(root.textContent).toContain('所选渠道额度')
    expect(fetchMock.mock.calls.some(([path]) => path.endsWith('/fingerprint'))).toBe(false)
  })

  it('手选停用凭据时也能取到仅归属该凭据的启用模型', async () => {
    const { select, choose } = await openPage()
    choose('key', '21')
    await nextTick()
    expect(Array.from(select('model').options, o => o.value)).toEqual(['stopped-only'])
    expect(select('model').value).toBe('stopped-only')
  })

  it('一轮只提交一次，部分评分展示候选、有效样本、失败原因和参考库版本', async () => {
    const response = pendingResponse()
    const { root, start, fetchMock } = await openPage(path => path.endsWith('/fingerprint') ? response.promise : undefined)
    start().click()
    start().click()
    const requests = fetchMock.mock.calls.filter(([path]) => path.endsWith('/fingerprint'))
    expect(requests).toHaveLength(1)
    expect(JSON.parse(String(requests[0][1]?.body))).toEqual({ model: 'alpha', key_id: 22 })
    response.resolve(json(partial))
    await vi.waitFor(() => expect(root.querySelector('.fp-result')).toBeTruthy())
    const text = root.querySelector('.fp-result')!.textContent || ''
    expect(text).toContain('部分评分')
    expect(text).toContain('候选甲')
    expect(text).toContain('1.2346')
    expect(text).toContain('—')
    expect(text).toContain('alpha → alpha-upstream')
    expect(text).toContain(fmtTime(partial.reference_built_at))
    expect(text).toContain('有效数字不足')
  })

  it('点击取消会中断请求，晚到的成功响应不会覆盖取消状态', async () => {
    const response = pendingResponse()
    let signal: AbortSignal | null | undefined
    const { root, start } = await openPage((path, init) => {
      if (path.endsWith('/fingerprint')) {
        signal = init?.signal
        return response.promise
      }
    })
    start().click()
    await nextTick()
    root.querySelectorAll<HTMLButtonElement>('.fp-actions button')[1].click()
    expect(signal?.aborted).toBe(true)
    // 模拟忽略 abort 并返回有效结果的传输层。
    response.resolve(json(partial))
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(root.textContent).toContain('已取消本次指纹检测')
    expect(root.querySelector('.fp-result')).toBeNull()
    expect(start().disabled).toBe(false)
  })

  it('切换渠道时丢弃旧模型列表，离开检测页时中断正在采样的请求', async () => {
    const oldBindings = pendingResponse()
    const response = pendingResponse()
    let signal: AbortSignal | null | undefined
    const { choose, select, start, router } = await openPage((path, init) => {
      if (path.endsWith('/1/models')) return oldBindings.promise
      if (path.endsWith('/fingerprint')) {
        signal = init?.signal
        return response.promise
      }
    })
    choose('channel', '1')
    await nextTick()
    choose('channel', '2')
    await vi.waitFor(() => expect(select('model').value).toBe('alpha'))
    oldBindings.resolve(json({ items: [{ public_name: 'late', enabled: true }] }))
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(Array.from(select('model').options, o => o.value)).toEqual(['alpha', 'beta'])
    start().click()
    await router.push('/console/channels')
    expect(signal?.aborted).toBe(true)
    response.resolve(json(partial))
  })
})
