package awsx

// PageCursor starts before the first page. Stop on PageComplete or PageRepeated.
type PageCursor struct {
	seen map[string]bool
}

// PageResult tells the list reader whether another request is needed.
type PageResult uint8

// Outcomes of reading a continuation token.
const (
	PageComplete PageResult = iota
	PageNext
	PageRepeated
)

// Advance accepts only a new nonempty token for the next request.
func (c *PageCursor) Advance(token string) PageResult {
	if token == "" {
		return PageComplete
	}
	if c.seen[token] {
		return PageRepeated
	}
	if c.seen == nil {
		c.seen = make(map[string]bool)
	}
	c.seen[token] = true
	return PageNext
}
