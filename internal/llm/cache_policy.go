package llm

// ProtocolHasEffortScopedCache reports whether the wire protocol partitions
// prompt cache entries by reasoning effort or thinking budget.
//
// OpenAI Responses renders reasoning.effort into the model preamble before the
// prompt prefix, and Anthropic Messages maps effort to thinking.budget_tokens
// (or disables thinking), invalidating cached message prefixes whenever effort
// changes across stages or turns.
func ProtocolHasEffortScopedCache(protocol string) bool {
	switch protocol {
	case ProtocolOpenAIResponses, ProtocolAnthropic:
		return true
	default:
		return false
	}
}

// EffortScopedCache reports whether this client's protocol partitions prompt
// cache entries by reasoning effort or thinking budget.
func (c *Client) EffortScopedCache(_ string) bool {
	if c == nil {
		return false
	}
	return ProtocolHasEffortScopedCache(c.Provider.Protocol)
}
