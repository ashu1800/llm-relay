import { describe, expect, it } from 'vitest'
import { protocolFlowView, upstreamPinHint, upstreamPinShortLabel } from './protocolFlow'

describe('upstreamPinShortLabel / upstreamPinHint', () => {
  it('空值不显示徽标与提示', () => {
    expect(upstreamPinShortLabel('')).toBe('')
    expect(upstreamPinHint('')).toBe('')
  })

  it('Responses 限定的提示同时说明严格协议过滤与原生直通', () => {
    const hint = upstreamPinHint('openai-responses')
    expect(hint).toContain('不会跨协议降级')
    expect(hint).toContain('/v1/responses')
    expect(upstreamPinShortLabel('openai-responses')).toBe('Responses')
  })
})


describe('protocolFlowView', () => {
  it('只有 protocol_passthrough=true 才标「原协议直通」', () => {
    const v = protocolFlowView({
      inbound_protocol: 'openai-responses',
      upstream_protocol: 'openai-responses',
      protocol_passthrough: true
    })
    expect(v.label).toBe('原协议直通')
    expect(v.tone).toBe('is-direct')
  })

  it('协议名相同但未直通时（Responses 经 Chat 往返的历史行）不谎报直通', () => {
    const v = protocolFlowView({
      inbound_protocol: 'openai-responses',
      upstream_protocol: 'openai-responses',
      protocol_passthrough: false
    })
    expect(v.label).not.toBe('原协议直通')
    expect(v.tone).toBe('is-relay')
    expect(v.title).toContain('通用语')
  })

  it('跨协议时标「协议转译」，即便误带了 passthrough=true 之外的分支也如实展示', () => {
    const v = protocolFlowView({
      inbound_protocol: 'openai-responses',
      upstream_protocol: 'openai-chat',
      protocol_passthrough: false
    })
    expect(v.label).toBe('协议转译')
    expect(v.tone).toBe('is-trans')
    expect(v.upstream).toBe('openai-chat')
  })

  it('缓存命中单独标「缓存重放」，不拿入站协议冒充上游协议', () => {
    const v = protocolFlowView({
      cache_hit: true,
      inbound_protocol: 'openai-responses',
      upstream_protocol: '',
      protocol_passthrough: false
    })
    expect(v.label).toBe('缓存重放')
    expect(v.tone).toBe('is-cache')
  })

  it('未打上游（无 upstream_protocol、非缓存）时提示没有实际出站协议', () => {
    const v = protocolFlowView({ inbound_protocol: 'openai-responses', upstream_protocol: '' })
    expect(v.tone).toBe('is-relay')
    expect(v.title).toContain('没有实际出站协议')
  })

  it('入站协议为空时按 openai-chat 兜底', () => {
    expect(protocolFlowView({}).inbound).toBe('openai-chat')
  })
})
