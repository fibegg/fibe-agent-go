package types

// modeCode tracks Markdown boundaries without buffering lines or delaying
// stream chunks. Delimiter runs can cross any number of provider callbacks.
type modeCode struct {
	fence, delimiter       byte
	fenceLen, runLen       int
	inlineLen, indent      int
	body, closing, escaped bool
}

func (c *modeCode) literal() bool {
	return c.fence != 0 || c.inlineLen != 0 || c.indent >= 4
}

func (c *modeCode) finishRun() {
	switch {
	case !c.body && c.indent < 4 && c.runLen >= 3:
		if c.fence == 0 {
			c.fence, c.fenceLen = c.delimiter, c.runLen
		} else if c.delimiter == c.fence && c.runLen >= c.fenceLen {
			c.closing = true // valid only if the rest of the line is blank
		}
	case c.fence == 0 && c.delimiter == '`':
		if c.inlineLen == 0 {
			c.inlineLen = c.runLen
		} else if c.inlineLen == c.runLen {
			c.inlineLen = 0
		}
	}
	c.delimiter, c.runLen = 0, 0
	c.body, c.escaped = true, false
}

func (c *modeCode) advance(text string) {
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if c.runLen > 0 {
			if ch == c.delimiter {
				c.runLen++
				continue
			}
			c.finishRun()
		}
		if ch == '\n' {
			if c.closing {
				*c = modeCode{}
			} else {
				*c = modeCode{fence: c.fence, fenceLen: c.fenceLen}
			}
			continue
		}
		if !c.body && (ch == ' ' || ch == '\t') {
			if ch == '\t' {
				c.indent = 4
			} else {
				c.indent++
			}
			continue
		}
		if ch != ' ' && ch != '\t' && ch != '\r' {
			c.closing = false
		}
		fenceStart := !c.body && c.indent < 4 && (ch == '`' || ch == '~')
		inlineStart := c.fence == 0 && ch == '`' && (c.inlineLen > 0 || !c.escaped)
		if fenceStart || inlineStart {
			c.delimiter, c.runLen = ch, 1
			continue
		}
		c.body = true
		c.escaped = ch == '\\' && !c.escaped
	}
}
