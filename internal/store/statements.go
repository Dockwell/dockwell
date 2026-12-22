// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
)

const (
	cachedStatements = 12
	maxStatementSQL  = 1024
	maxStatementArgs = 16
	statementSamples = 32
)

type statementSample struct {
	query string
	hits  int
}

// statementCache belongs to one SQLite pool. database/sql prepares each
// admitted statement once per physical connection, as that connection uses it.
type statementCache struct {
	mu         sync.Mutex
	statements map[string]int
	prepared   [cachedStatements]*sql.Stmt
	samples    [statementSamples]statementSample
	next       int
	preparing  string
	closed     bool
}

func (c *statementCache) find(query string, args int) (*sql.Stmt, uint32) {
	if query == "" || len(query) > maxStatementSQL || args > maxStatementArgs {
		return nil, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot, ok := c.statements[query]; ok {
		return c.prepared[slot], 1 << uint(slot)
	}
	if c.closed || c.preparing == query || len(c.statements) == cachedStatements {
		return nil, 0
	}
	// The store makes placeholder lists and multi-row VALUES from input
	// sizes. Keep those shapes out of admission, including short lists.
	if strings.Contains(query, " IN (?") || strings.Contains(query, "), (") {
		return nil, 0
	}
	for i := range c.samples {
		if c.samples[i].query == query {
			if c.samples[i].hits < statementSamples {
				c.samples[i].hits++
			}
			return nil, 0
		}
	}
	c.samples[c.next] = statementSample{query: query, hits: 1}
	c.next = (c.next + 1) % len(c.samples)
	return nil, 0
}

// prepare admits at most one repeatedly used query between transactions. A
// miss must run directly inside the current transaction: preparing through
// the pool while holding its only write connection would deadlock.
func (c *statementCache) prepare(ctx context.Context, pool *sql.DB) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed || c.preparing != "" || len(c.statements) == cachedStatements {
		c.mu.Unlock()
		return
	}
	var best *statementSample
	for i := range c.samples {
		sample := &c.samples[i]
		if sample.hits >= 3 && (best == nil || sample.hits > best.hits) {
			best = sample
		}
	}
	if best == nil {
		c.mu.Unlock()
		return
	}
	query := best.query
	*best = statementSample{}
	c.preparing = query
	c.mu.Unlock()

	stmt, err := pool.PrepareContext(ctx, query)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.preparing = ""
	if err != nil {
		return // The query's normal transaction reports execution errors.
	}
	if c.closed {
		_ = stmt.Close()
		return
	}
	if c.statements == nil {
		c.statements = make(map[string]int, cachedStatements)
	}
	c.prepared[len(c.statements)] = stmt
	c.statements[query] = len(c.statements)
	if len(c.statements) == cachedStatements {
		// Do not evict working statements. Variable-size queries cannot add
		// to the bound or keep pushing other statements out.
		c.samples = [statementSamples]statementSample{}
	}
}

func (c *statementCache) close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	var err error
	for _, stmt := range c.prepared {
		if stmt != nil {
			// database/sql defers finalization until transactions and rows
			// using their derived statements have released them.
			err = errors.Join(err, stmt.Close())
		}
	}
	c.statements = nil
	c.prepared = [cachedStatements]*sql.Stmt{}
	c.samples = [statementSamples]statementSample{}
	return err
}
