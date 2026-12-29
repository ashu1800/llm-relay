package model

// 两个查询都以 channel_models 为当前模型。空数组代表显式覆盖全部，
// SQL NULL 或损坏的范围不能扩大授权；用 jsonb_exists 避免与 ORM 占位符冲突。
const matchingChannelKey = `channel_keys.channel_id = channel_models.channel_id
 AND channel_keys.enabled = true AND jsonb_typeof(channel_keys.models) = 'array'
 AND (channel_keys.models = '[]'::jsonb OR jsonb_exists(channel_keys.models, channel_models.public_name))`

// ChannelKeyJoin 为每把可服务该模型的凭据生成一个候选。
const ChannelKeyJoin = "JOIN channel_keys ON " + matchingChannelKey

// HasChannelKey 用于只需要判断模型可路由性、不能重复计算模型的查询。
const HasChannelKey = "EXISTS (SELECT 1 FROM channel_keys WHERE " + matchingChannelKey + ")"

// ChannelKeyProtocolSQL 和 EffectiveChannelProtocol 分别给查询过滤与转发、探测使用。
const ChannelKeyProtocolSQL = "COALESCE(NULLIF(channel_keys.protocol, ''), channels.protocol)"

func EffectiveChannelProtocol(channelProtocol, keyProtocol string) string {
	if keyProtocol != "" {
		return keyProtocol
	}
	return channelProtocol
}

func ValidChannelKeyProtocol(protocol string) bool {
	switch protocol {
	case "", ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolAnthropic, ProtocolGemini, ProtocolEmbeddings, ProtocolCustom:
		return true
	default:
		return false
	}
}

// ValidAPIKeyUpstreamProtocol 校验下游调用密钥的「限定上游协议」。
// 空串 = 不限制；非空必须是能承接对话请求的出站协议（即排除 embeddings，
// 与 api.chatChannelProtocols 同一集合 —— 改这里时同步核对 api/protocols.go）。
func ValidAPIKeyUpstreamProtocol(protocol string) bool {
	return ValidChannelKeyProtocol(protocol) && protocol != ProtocolEmbeddings
}
