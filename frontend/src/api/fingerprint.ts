// 模型数字指纹检测的 API 封装。
//
// 接口是同步长请求：服务端最多发起 3 次真实采样（单个样本 60 秒、参考库加载 45 秒），
// 总预算 4 分钟。前端兜底超时放到 255 秒，留一点余量让服务端先返回自己的
// 超时/失败结果；同时把取消信号交给客户端，离页或点「取消」时中断 fetch。
import { api } from './client'

/** 一轮检测最多发起的真实上游请求数（与后端 challengeCount 一致） */
export const FINGERPRINT_MAX_REQUESTS = 3
/** 前端兜底超时：服务端总预算 4 分钟，前端略长一点避免抢先掐断 */
export const FINGERPRINT_TIMEOUT_MS = 255_000
export const FINGERPRINT_TIMEOUT_MESSAGE = '指纹检测超时，服务端可能仍在收尾，请稍后重试'
export const FINGERPRINT_CANCEL_MESSAGE = '已取消指纹检测'

export type FingerprintDecision = 'scored' | 'partial' | 'unscorable' | 'not_model'

export interface FingerprintSample {
  expected_count: number
  parsed_numbers: number
  accepted: boolean
  error?: string
}

export interface FingerprintCandidate {
  model: string
  display_name: string
  /** SDK 的原始排序分（可正可负，不是概率） */
  score: number
  /** 参考库内的闭集校准概率（0..1）；partial / not_model / unscorable 或校准不匹配时为 null */
  probability: number | null
}

export interface FingerprintResult {
  channel_id: number
  key_id: number
  protocol: string
  model: string
  upstream_model: string
  reference_built_at: string
  decision: FingerprintDecision
  used_samples: number
  samples: FingerprintSample[]
  candidates: FingerprintCandidate[]
}

export interface FingerprintRequest {
  model: string
  /** 必须是已保存且非零的渠道凭据 ID */
  key_id: number
}

export interface FingerprintRunOptions {
  signal?: AbortSignal
  /** 单测可注入更短的超时；生产默认 255 秒 */
  timeoutMs?: number
}

/** 对指定已保存渠道发起一轮指纹检测（会真实调用上游，消耗该渠道额度）。 */
export function runFingerprint(
  channelId: number,
  payload: FingerprintRequest,
  opts: FingerprintRunOptions = {}
): Promise<FingerprintResult> {
  return api.post<FingerprintResult>(
    `/channels/${channelId}/fingerprint`,
    payload,
    opts.timeoutMs ?? FINGERPRINT_TIMEOUT_MS,
    {
      signal: opts.signal,
      timeoutMessage: FINGERPRINT_TIMEOUT_MESSAGE,
      cancelMessage: FINGERPRINT_CANCEL_MESSAGE
    }
  )
}
