package logging

import "unicode/utf8"

// Field sanitizes a client-controlled string before it is put into a log
// attribute: control characters are replaced and the value is capped at 64
// bytes. Standard Text/JSON handlers quote control characters already; this
// guard also bounds record size for custom handlers and downstream pipelines.
func Field(s string) string {
	const max = 64
	if s == "" {
		return ""
	}
	b := make([]byte, 0, max+len("…"))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			r = '?'
		}
		if len(b)+utf8.RuneLen(r) > max {
			b = utf8.AppendRune(b, '…')
			break
		}
		b = utf8.AppendRune(b, r)
	}
	return string(b)
}
