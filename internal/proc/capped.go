package proc

import "bytes"

type CappedBuffer struct {
	buf       bytes.Buffer
	Limit     int
	truncated bool
}

func (c *CappedBuffer) Write(p []byte) (int, error) {
	n := max(min(len(p), c.Limit-c.buf.Len()), 0)
	c.buf.Write(p[:n])
	c.truncated = c.truncated || n < len(p)
	return len(p), nil
}

func (c *CappedBuffer) String() string  { return c.buf.String() }
func (c *CappedBuffer) Truncated() bool { return c.truncated }
