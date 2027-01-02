package llm

// EffortScopedCache reports whether this client's protocol partitions prompt
// cache entries by reasoning effort or thinking budget.
//
// OpenAI Responses renders reasoning.effort into the model preamble before the
// prompt prefix, and Anthropic Messages maps effort to thinking.budget_tokens
// (or disables thinking), invalidating cached message prefixes whenever effort
// changes across stages or turns.
func (c *Client) EffortScopedCache(_ string) bool {
	if c == nil {
		return false
	}
	switch c.Provider.Protocol {
	case ProtocolOpenAIResponses, ProtocolAnthropic:
		return true
	default:
		return false
	}
}

// ToolChoiceNoneBreaksCache reports whether this client requires wire
// tool_choice to stay unset rather than sending tool_choice="none".
func (c *Client) ToolChoiceNoneBreaksCache(_ string) bool {
	return c != nil && c.Provider.Protocol == ProtocolAnthropic
}

// AdaptiveToolChoiceCache reports whether this client supports keeping wire
// tool_choice stable ("") on initial internally disabled turns and escalating
// to tool_choice="none" after a prohibited tool call or on the final turn.
func (c *Client) AdaptiveToolChoiceCache(_ string) bool {
	if c == nil {
		return false
	}
	switch c.Provider.Protocol {
	case "", ProtocolOpenAIChat, ProtocolOpenAIResponses:
		return true
	default:
		return false
	}
}
