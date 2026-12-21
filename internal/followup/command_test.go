package followup

import "testing"

func TestParseRecheck(t *testing.T) {
	const cmd = "/margo recheck"
	for _, tt := range []struct {
		name, body, reason string
		ok                 bool
	}{
		{"alone", cmd, "", true},
		{"whitespace", "  " + cmd + " \t\r\nFixed `x`.\r\nTry again.", "Fixed `x`.\nTry again.", true},
		{"before and after", "Fixed it.\n" + cmd + "\nTests pass.", "Fixed it.\nTests pass.", true},
		{"quote ended", "> old\n\n" + cmd + "\nFixed", "Fixed", true},
		{"fence ended", "~~~go\nexample\n~~~~\n" + cmd, "", true},
		{"comment ended", "<!-- hidden -->\n" + cmd + "\nDone <!-- note -->", "Done", true},
		{"empty", "", "", false},
		{"escaped quote", "示例 \\<blockquote>\n\n" + cmd + "\n检查锁", "示例 \\<blockquote>\n检查锁", true},
		{"escaped close inside quote", "<blockquote>\n\n\\</blockquote>\n\n" + cmd + "\n\n</blockquote>", "", false},
		{"html quote paragraphs", "<blockquote>\n\n" + cmd + "\n\n</blockquote>", "", false},
		{"html inline code", "foo <code>\n" + cmd + "\n</code>", "", false},
		{"literal comment", "`<!--`\n\n" + cmd, "`<!--`", true},
		{"literal block", "```\n<!--\n```\n" + cmd, "", true},
		{"nested fence", "- ```go\n  " + cmd + "\n  ```", "", false},
		{"html quote", "<blockquote>\n" + cmd + "\n</blockquote>", "", false},
		{"html pre", "<pre>\n" + cmd + "\n</pre>", "", false},
		{"mention", "@margo recheck", "", false},
		{"prose", "please run " + cmd, "", false},
		{"argument", cmd + " fixed", "", false},
		{"unknown", "/margo check", "", false},
		{"old", "/margo review", "", false},
		{"case", "/Margo recheck", "", false},
		{"quote", " > " + cmd, "", false},
		{"lazy quote", "> example\ncontinued\n" + cmd, "", false},
		{"backticks", "````go\n```\n" + cmd + "\n````", "", false},
		{"tilde", "  ~~~\n```\n" + cmd, "", false},
		{"spaces", "    " + cmd, "", false},
		{"tab", " \t" + cmd, "", false},
		{"inline", "`" + cmd + "`", "", false},
		{"multiline inline", "example ``with `\n" + cmd + "\n``", "", false},
		{"comment", "note <!--\n\n" + cmd + "\n-->", "", false},
		{"unterminated comment", "<!--\n" + cmd, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reason, ok := ParseRecheck(tt.body)
			if reason != tt.reason || ok != tt.ok {
				t.Fatalf("ParseRecheck(%q) = (%q, %t), want (%q, %t)", tt.body, reason, ok, tt.reason, tt.ok)
			}
		})
	}
}
