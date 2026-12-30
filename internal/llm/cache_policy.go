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

// ProtocolRequiresStableToolChoice reports whether sending tool_choice="none"
// conflicts with protocol features (such as Anthropic thinking blocks) or
// invalidates cached prefixes unconditionally.
func ProtocolRequiresStableToolChoice(protocol string) bool {
	return protocol == ProtocolAnthropic
}

// ProtocolSupportsAdaptiveToolChoice reports whether the wire protocol supports
// keeping wire tool_choice stable ("") on initial internally disabled turns
// and escalating to tool_choice="none" after a prohibited tool call or on the
// final turn.
func ProtocolSupportsAdaptiveToolChoice(protocol string) bool {
	switch protocol {
	case "", ProtocolOpenAIChat, ProtocolOpenAIResponses:
		return true
	default:
		return false
	}
}

// ToolChoiceNoneBreaksCache reports whether this client requires wire
// tool_choice to stay unset rather than sending tool_choice="none".
func (c *Client) ToolChoiceNoneBreaksCache(_ string) bool {
	if c == nil {
		return false
	}
	return ProtocolRequiresStableToolChoice(c.Provider.Protocol)
}

// AdaptiveToolChoiceCache reports whether this client supports adaptive stable
// tool_choice across internally disabled turns.
func (c *Client) AdaptiveToolChoiceCache(_ string) bool {
	if c == nil {
		return false
	}
	return ProtocolSupportsAdaptiveToolChoice(c.Provider.Protocol)
}
