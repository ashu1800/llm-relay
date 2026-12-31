import { afterEach, describe, expect, it, vi } from 'vitest'
import { ApiError, setOnUnauthorized } from './client'
import {
  FINGERPRINT_CANCEL_MESSAGE,
  FINGERPRINT_TIMEOUT_MESSAGE,
  FINGERPRINT_TIMEOUT_MS,
  runFingerprint,
  type FingerprintResult
} from './fingerprint'

function mockResponse(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    text: async () => JSON.stringify(body)
  } as Response
}

function abortableFetch(): ReturnType<typeof vi.fn> {
  return vi.fn(
    (_url: string, init?: RequestInit) =>
      new Promise<Response>((_resolve, reject) => {
        const signal = init?.signal as AbortSignal | undefined
        if (!signal) return
        const fail = () => reject(signal.reason ?? new DOMException('Aborted', 'AbortError'))
        if (signal.aborted) fail()
        else signal.addEventListener('abort', fail, { once: true })
      })
  )
}

afterEach(() => {
  vi.unstubAllGlobals()
  setOnUnauthorized(() => {})
})

describe('runFingerprint', () => {
  it('向 /api/admin/channels/:id/fingerprint 发 POST，请求体为 model 与非零 key_id', async () => {
    const result: FingerprintResult = {
      channel_id: 7,
      key_id: 12,
      protocol: 'openai-chat',
      model: 'gpt-x',
      upstream_model: 'gpt-x-2024',
      reference_built_at: '2026-12-01T00:00:00Z',
      decision: 'scored',
      used_samples: 3,
      samples: [{ expected_count: 300, parsed_numbers: 300, accepted: true }],
      candidates: [{ model: 'm1', display_name: 'Model One', score: 1.25, probability: 0.9 }]
    }
    const fetchMock = vi.fn().mockResolvedValue(mockResponse(result))
    vi.stubGlobal('fetch', fetchMock)

    const ac = new AbortController()
    const res = await runFingerprint(7, { model: 'gpt-x', key_id: 12 }, { signal: ac.signal })

    expect(res).toEqual(result)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/admin/channels/7/fingerprint')
    expect(init.method).toBe('POST')
    expect(JSON.parse(init.body)).toEqual({ model: 'gpt-x', key_id: 12 })
    expect(init.headers['Content-Type']).toBe('application/json')
    expect(init.signal).toBeInstanceOf(AbortSignal)
    expect(FINGERPRINT_TIMEOUT_MS).toBe(255_000)
  })

  it('主动取消时抛出 aborted 的 ApiError，而不是网络错误或超时', async () => {
    vi.stubGlobal('fetch', abortableFetch())
    const ac = new AbortController()
    const p = runFingerprint(7, { model: 'gpt-x', key_id: 12 }, { signal: ac.signal })
    ac.abort()
    const err = await p.catch((e) => e)
    expect(err).toBeInstanceOf(ApiError)
    expect(err.aborted).toBe(true)
    expect(err.status).toBe(0)
    expect(err.message).toBe(FINGERPRINT_CANCEL_MESSAGE)
  })

  it('兜底超时走可定制的超时文案，且不被误判为主动取消', async () => {
    vi.stubGlobal('fetch', abortableFetch())
    const err = await runFingerprint(7, { model: 'gpt-x', key_id: 12 }, { timeoutMs: 15 }).catch((e) => e)
    expect(err).toBeInstanceOf(ApiError)
    expect(err.aborted).toBe(false)
    expect(err.status).toBe(0)
    expect(err.message).toBe(FINGERPRINT_TIMEOUT_MESSAGE)
  })

  it('401 沿用管理 API 的全局会话过期处理并保留后端错误消息', async () => {
    const unauthorized = vi.fn()
    setOnUnauthorized(unauthorized)
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(mockResponse({ error: { message: '会话已过期' } }, 401))
    )
    const err = await runFingerprint(7, { model: 'gpt-x', key_id: 12 }).catch((e) => e)
    expect(err).toBeInstanceOf(ApiError)
    expect(err.status).toBe(401)
    expect(err.message).toBe('会话已过期')
    expect(err.aborted).toBe(false)
    expect(unauthorized).toHaveBeenCalledTimes(1)
  })
})
