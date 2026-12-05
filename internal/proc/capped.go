package proc

import "bytes"

type CappedBuffer struct {
	buf   bytes.Buffer
	Limit int
}

func (c *CappedBuffer) Write(p []byte) (int, error) {
	if remaining := c.Limit - c.buf.Len(); remaining > 0 {
		c.buf.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}

func (c *CappedBuffer) String() string { return c.buf.String() }
