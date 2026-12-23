package ops

import (
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// AnswerAge is how old a node's answer to GET /facts can be: it builds at most one a second.
const AnswerAge = time.Second

// Cache holds the last answer built and when, so a node builds at most one a second.
type Cache struct {
	at   core.Tick
	body []byte
}

// Fresh is the answer built within a second before now, or nil.
func (c *Cache) Fresh(now core.Tick) []byte {
	if c.body == nil || now-c.at >= core.Tick(AnswerAge/time.Microsecond) {
		return nil
	}
	return c.body
}

// At is when the answer it holds was built.
func (c *Cache) At() core.Tick { return c.at }

// Keep takes body, built at now.
func (c *Cache) Keep(now core.Tick, body []byte) { c.at, c.body = now, body }
