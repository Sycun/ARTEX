package traffic

import (
	"context"
	"time"
)

// CountAnnualStats counts HTTP exchanges, raw TCP streams and raw UDP
// datagrams in [startUnix, endUnix). DNS is counted only when a legacy
// dns_queries table is present. It honors ctx cancellation and degrades
// (ok=false) when the SQLite index cannot be read. This total is not
// task-scoped: enterprise reports use PGStore.CountAnnualExchanges instead.
func (t *Traffic) CountAnnualStats(ctx context.Context, startUnix, endUnix int64) (httpExchanges, netFlows, dnsQueries int64, ok bool) {
	if t == nil || t.db == nil {
		return 0, 0, 0, false
	}
	if err := t.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM exchanges WHERE ts >= ? AND ts < ?`,
		startUnix, endUnix,
	).Scan(&httpExchanges); err != nil {
		return 0, 0, 0, false
	}
	var tcp, udp int64
	if err := t.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM raw_tcp_streams WHERE started_at >= ? AND started_at < ?`,
		startUnix, endUnix,
	).Scan(&tcp); err == nil {
		netFlows += tcp
	}
	if err := t.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM raw_udp_datagrams WHERE ts >= ? AND ts < ?`,
		startUnix, endUnix,
	).Scan(&udp); err == nil {
		netFlows += udp
	}
	_ = t.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM dns_queries WHERE ts >= ? AND ts < ?`,
		startUnix, endUnix,
	).Scan(&dnsQueries)
	return httpExchanges, netFlows, dnsQueries, true
}

// CountAnnualExchanges counts PostgreSQL traffic rows for the given task ids
// in [start, end). An empty task list counts nothing.
func (s *PGStore) CountAnnualExchanges(ctx context.Context, start, end time.Time, taskIDs []string) (int64, error) {
	if taskIDs == nil {
		taskIDs = []string{}
	}
	var n int64
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM traffic_exchanges
WHERE ts >= $1 AND ts < $2 AND task_id = ANY($3::text[])`, start.UTC(), end.UTC(), taskIDs).Scan(&n)
	return n, err
}
