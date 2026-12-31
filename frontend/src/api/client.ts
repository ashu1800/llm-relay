// 管理后台 API 客户端。本地自用，无鉴权头。
const BASE = '/api/admin'

// 请求超时上限。管理后台的正常请求在几百毫秒量级，15 秒已经非常宽裕；
// 没有它的话，后端卡住（或代理层挂起）时页面会永远停在加载态 ——
// 既不成功也不失败，用户只能干等或刷新。
const REQUEST_TIMEOUT_MS = 15_000

// ApiError 用 class 而不是普通对象：instanceof Error 为真、带堆栈，
// 控制台与上报工具都能认。字段形状（message / status）与原来的接口一致，
// 调用方 catch (e: any) 的用法不受影响。
export class ApiError extends Error {
  status: number
  /** 请求是否由调用方主动取消（区别于网络失败与超时） */
  aborted: boolean
  constructor(message: string, status: number, aborted = false) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.aborted = aborted
  }
}

/** 单次请求的附加选项：取消信号与可定制的超时/取消文案。 */
export interface RequestOptions {
  signal?: AbortSignal
  timeoutMessage?: string
  cancelMessage?: string
}

// 把调用方的取消信号与兜底超时信号合成一个。
// 浏览器支持 AbortSignal.any 时直接用它；否则手工转发两者的 abort 事件。
function combineSignals(primary?: AbortSignal | null, timeout?: AbortSignal | null): AbortSignal | undefined {
  if (!primary) return timeout ?? undefined
  if (!timeout) return primary
  const any = (AbortSignal as unknown as { any?: (signals: AbortSignal[]) => AbortSignal }).any
  if (typeof any === 'function') return any.call(AbortSignal, [primary, timeout])
  const ctrl = new AbortController()
  if (primary.aborted) {
    ctrl.abort(primary.reason)
    return ctrl.signal
  }
  if (timeout.aborted) {
    ctrl.abort(timeout.reason)
    return ctrl.signal
  }
  const forward = (src: AbortSignal) => () => ctrl.abort(src.reason)
  primary.addEventListener('abort', forward(primary), { once: true })
  timeout.addEventListener('abort', forward(timeout), { once: true })
  return ctrl.signal
}

// 网络层失败时的提示文案。
//
// fetch 只在「请求根本没到达服务端」时抛异常（服务没起来、连接被中断、
// 被浏览器扩展拦截），此时它给的是英文的 "Failed to fetch" ——
// 直接显示给用户等于没说，尤其在这种整页中文的界面里。
// 所以换成能指出下一步的中文说明。
const NETWORK_ERROR = '无法连接到后端服务，请确认服务正在运行（默认 http://127.0.0.1:8888）'
const TIMEOUT_ERROR = '请求超时（15 秒无响应），后端可能正忙，请稍后重试'

// 超时提示要带上真实的上限：更新接口用的是分钟级超时，
// 沿用「15 秒」那句会让人以为超时时间被改短了
function timeoutError(timeoutMs?: number): string {
  if (!timeoutMs || timeoutMs === REQUEST_TIMEOUT_MS) return TIMEOUT_ERROR
  const secs = Math.round(timeoutMs / 1000)
  return `请求超时（${secs} 秒无响应）。更新与回滚是异步任务，若已启动可在进度里继续查看`
}

// 全局 401 收口。
//
// 登录上线后，管理接口的任何 401 都意味着「没有会话或会话已过期」，
// 分散到每个调用点去处理必然漏。这里集中监听，由 router 在启动时注册
// 处理器（跳转登录页并带上当前地址）；本模块不 import router/store，
// 避免循环依赖。/auth/* 自身的 401 是「密钥错误」的正常反馈，不触发跳转。
let onUnauthorized: (() => void) | null = null

export function setOnUnauthorized(fn: () => void) {
  onUnauthorized = fn
}

async function request<T>(
  path: string,
  init?: RequestInit,
  timeoutMs?: number,
  opts?: RequestOptions
): Promise<T> {
  const externalSignal = init?.signal ?? opts?.signal ?? undefined
  const timeoutSignal = AbortSignal.timeout(timeoutMs ?? REQUEST_TIMEOUT_MS)
  // 调用方传了取消信号时也要保留兜底超时：两者任一触发都中断 fetch。
  const signal = combineSignals(externalSignal, timeoutSignal)
  let res: Response
  let text = ''
  try {
    res = await fetch(BASE + path, {
      ...init,
      // headers 放在 ...init 之后做合并（而不是之前的位置）：
      // 原来写在前面，调用方一旦传 headers 会把 Content-Type 整体覆盖掉。
      // 展开合并让默认头始终在场，调用方的头优先。
      headers: { 'Content-Type': 'application/json', ...init?.headers },
      signal
    })
    // 读体也必须在同一个取消/超时捕获范围内：长请求的响应体可能尚未读完
    // 就触发超时或用户取消，否则这里会抛出未归类的 AbortError/TimeoutError。
    text = await res.text()
  } catch (e: any) {
    // 主动取消优先于超时判断：用户点了取消时不应显示「超时」或「无法连接」。
    if (externalSignal?.aborted) {
      throw new ApiError(opts?.cancelMessage || '请求已取消', 0, true)
    }
    const timedOut = e?.name === 'TimeoutError' || timeoutSignal.aborted
    const msg = timedOut
      ? (opts?.timeoutMessage || timeoutError(timeoutMs))
      : NETWORK_ERROR
    throw new ApiError(msg, 0)
  }
  let data: any = null
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      data = { raw: text }
    }
  }
  if (!res.ok) {
    if (res.status === 401 && !path.startsWith('/auth/')) {
      onUnauthorized?.()
    }
    const msg = data?.error?.message || data?.message || '请求失败 ' + res.status
    throw new ApiError(msg, res.status)
  }
  return data as T
}

export const api = {
  // get 也接受自定义超时：检测更新要真的访问 api.github.com，
  // 国内直连时十几秒是常态，用 15 秒默认值会把「网络慢」表现成「检测失败」。
  get: <T>(path: string, timeoutMs?: number) => request<T>(path, undefined, timeoutMs),
  post: <T>(path: string, body: unknown, timeoutMs?: number, opts?: RequestOptions) =>
    request<T>(path, { method: 'POST', body: JSON.stringify(body), signal: opts?.signal }, timeoutMs, opts),
  put: <T>(path: string, body: unknown) =>
    request<T>(path, { method: 'PUT', body: JSON.stringify(body) }),
  del: <T>(path: string) => request<T>(path, { method: 'DELETE' })
}
