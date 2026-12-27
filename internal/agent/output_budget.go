package agent

// Use the existing context reserve as a ceiling for reasoning plus visible
// output. Leave other protocols and probes on their provider defaults.
func defaultOutputLimit(client Streamer, contextWindow int, model string) int {
	c, ok := client.(interface{ NeedsBoundedOutput(string) bool })
	if !ok || !c.NeedsBoundedOutput(model) {
		return 0
	}
	return min(maxOutputTokenReserve, outputHeadroom(contextWindow))
}

func compactReplyFeedback(structured bool, retry int) string {
	instruction := "The reply hit the output limit. Keep reasoning brief and start the complete answer immediately. "
	if retry > 1 {
		instruction = "The reply hit the output limit. This is the last retry. Answer directly, using one short clause per point. Omit repeated context. "
	}
	if structured {
		return instruction + "Return only complete JSON. Shorten prose, preserving every required field, finding, and evidence reference."
	}
	return instruction + "Use short bullets under all required headings. Keep all locations, decisive facts, and open questions."
}
