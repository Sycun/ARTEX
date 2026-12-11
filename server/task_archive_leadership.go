package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"
)

const taskArchiveLockKey int64 = 7337741012

var errTaskArchiveLeadershipLost = errors.New("task archive leadership lost")

// An archive operation touches both PostgreSQL and external files. Keep its
// recovery and execution serialized cluster-wide, rather than treating another
// API's running state as an interrupted process on every startup.
func tryTaskArchiveLock(ctx context.Context, pool *sql.DB) (*sql.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, taskArchiveLockKey).Scan(&locked); err != nil {
		discardSchedulerConn(conn)
		return nil, err
	}
	if !locked {
		return nil, conn.Close()
	}
	return conn, nil
}

type taskArchiveGuard struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	conn   *sql.Conn
	mu     sync.Mutex
	done   chan struct{}
}

func newTaskArchiveGuard(parent context.Context, conn *sql.Conn) *taskArchiveGuard {
	ctx, cancel := context.WithCancelCause(parent)
	g := &taskArchiveGuard{ctx: ctx, cancel: cancel, conn: conn, done: make(chan struct{})}
	go func() {
		defer close(g.done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if g.Check() != nil {
					return
				}
			}
		}
	}()
	return g
}

func (g *taskArchiveGuard) Check() error {
	if err := g.ctx.Err(); err != nil {
		return context.Cause(g.ctx)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	ctx, cancel := context.WithTimeout(g.ctx, 2*time.Second)
	defer cancel()
	// A pinned sql.Conn cannot silently reconnect to a replacement session.
	// Verify this exact session, rather than pinging the pool.
	if err := g.conn.PingContext(ctx); err != nil {
		cause := fmt.Errorf("%w: %v", errTaskArchiveLeadershipLost, err)
		g.cancel(cause)
		return cause
	}
	return g.ctx.Err()
}

func (g *taskArchiveGuard) Close() {
	g.cancel(context.Canceled)
	<-g.done
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var unlocked bool
	err := g.conn.QueryRowContext(ctx, `SELECT pg_advisory_unlock($1)`, taskArchiveLockKey).Scan(&unlocked)
	if err != nil || !unlocked {
		discardSchedulerConn(g.conn)
		return
	}
	_ = g.conn.Close()
}
