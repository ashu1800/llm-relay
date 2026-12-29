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

// ChannelKeyProtocolSQL 直接取凭据自己的 protocol：渠道级「默认上游协议 / 跟随渠道」已取消，
// 查询过滤、转发、探测一律只看 channel_keys.protocol（须与 buildCandidates 的非空校验同口径）。
const ChannelKeyProtocolSQL = "channel_keys.protocol"

func ValidChannelKeyProtocol(protocol string) bool {
	switch protocol {
	case ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolAnthropic, ProtocolGemini, ProtocolEmbeddings, ProtocolCustom:
		return true
	default:
		return false
	}
}

// ValidAPIKeyUpstreamProtocol 校验下游调用密钥的「限定上游协议」。
// 空串 = 不限制（这是下游调用密钥自己的限制开关，与上游凭据协议必填无关）；
// 非空必须是能承接对话请求的出站协议（即排除 embeddings，与 api.chatChannelProtocols 同一集合）。
func ValidAPIKeyUpstreamProtocol(protocol string) bool {
	switch protocol {
	case "", ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolAnthropic, ProtocolGemini, ProtocolCustom:
		return true
	default:
		return false
	}
}
