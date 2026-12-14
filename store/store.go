// Package store is the data-access layer. It owns an in-memory cache of the
// latest reading per channel (for instant reads) and the SQL queries against
// the latency_history table.
package store

import (
	"context"
	"database/sql"
	"log"
	"strings"
	"sync"
	"time"

	"mslatencytracker/config"
)

// LatencyReading is one measurement for a channel: the latest cached value,
// or one point in a history time series.
type LatencyReading struct {
	Timestamp int64   `json:"timestamp"`
	LatencyMs float64 `json:"latencyMs"`
}

// LatencySample is one channel measurement from a ping cycle, destined for
// the cache and the history table. A LatencyMs of -1 means the server was
// unreachable / timed out.
type LatencySample struct {
	World     config.World
	Channel   int
	LatencyMs float64
	Timestamp int64
}

// ChannelLatency is a reading plus its channel number.
type ChannelLatency struct {
	Channel int `json:"channel"`
	LatencyReading
}

// chanKey identifies one channel of one world in the latest-reading cache.
type chanKey struct {
	world   config.World
	channel int
}

// Store bundles the database handle with the in-memory latest-reading cache.
type Store struct {
	db *sql.DB

	mu     sync.RWMutex
	latest map[chanKey]LatencyReading
}

// New constructs a Store.
func New(db *sql.DB) *Store {
	return &Store{
		db:     db,
		latest: make(map[chanKey]LatencyReading),
	}
}

// RecordLatencyBatch updates the in-memory cache for every sample and appends
// them all to the history table in a single multi-row INSERT.
func (s *Store) RecordLatencyBatch(ctx context.Context, samples []LatencySample) {
	if len(samples) == 0 {
		return
	}

	// Release the lock before the slower database call below.
	s.mu.Lock()
	for _, sample := range samples {
		s.latest[chanKey{sample.World, sample.Channel}] = LatencyReading{
			LatencyMs: sample.LatencyMs,
			Timestamp: sample.Timestamp,
		}
	}
	s.mu.Unlock()

	// One placeholder group per sample: VALUES (?,?,?,?),(?,?,?,?)…
	// SQLite caps a statement at 32766 parameters, i.e. over 8k samples per
	// call — far beyond a full ping cycle.
	var query strings.Builder
	query.WriteString(`INSERT INTO latency_history (world, channel, recorded_at, latency_ms) VALUES `)
	args := make([]any, 0, len(samples)*4)
	for i, sample := range samples {
		if i > 0 {
			query.WriteByte(',')
		}
		query.WriteString("(?,?,?,?)")
		args = append(args, string(sample.World), sample.Channel, sample.Timestamp, sample.LatencyMs)
	}
	query.WriteString(` ON CONFLICT (world, channel, recorded_at) DO NOTHING`)

	if _, err := s.db.ExecContext(ctx, query.String(), args...); err != nil {
		// Log and move on: a failed insert shouldn't take down the whole
		// ping cycle; the in-memory cache is already updated.
		log.Printf("Failed to persist %d latency samples: %v", len(samples), err)
	}
}

// GetAllLatest returns the cached latest reading for every channel of a world
// that has reported at least once, in ascending channel order.
func (s *Store) GetAllLatest(w config.World) []ChannelLatency {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Start from an empty (non-nil) slice so the JSON output is `[]`, not
	// `null`, when there are no readings yet.
	results := []ChannelLatency{}

	ips := config.Servers[w]
	for i := range ips {
		channel := i + 1
		if reading, ok := s.latest[chanKey{w, channel}]; ok {
			results = append(results, ChannelLatency{Channel: channel, LatencyReading: reading})
		}
	}
	return results
}

// GetLatest returns the cached reading for one channel, and whether it exists.
func (s *Store) GetLatest(w config.World, channel int) (LatencyReading, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	reading, ok := s.latest[chanKey{w, channel}]
	return reading, ok
}

// GetAverage computes the average latency over the given period and the
// number of samples behind it; a count of 0 means there is no data.
// Unreachable readings (-1) are excluded.
func (s *Store) GetAverage(ctx context.Context, w config.World, channel int, period time.Duration) (avgMs float64, count int, err error) {
	since := time.Now().Add(-period).UnixMilli()

	// AVG over zero rows returns SQL NULL, hence the sql.NullFloat64.
	var avg sql.NullFloat64
	err = s.db.QueryRowContext(ctx,
		`SELECT AVG(latency_ms), COUNT(*)
		 FROM latency_history
		 WHERE world = ? AND channel = ? AND recorded_at >= ? AND latency_ms >= 0`,
		string(w), channel, since,
	).Scan(&avg, &count)
	return avg.Float64, count, err
}

// GetHistory returns every data point for a channel within the period,
// ordered oldest-first (ready for a time-series chart). Unlike GetAverage,
// unreachable readings (-1) are deliberately included so charts can show
// outage gaps rather than silently skipping them.
func (s *Store) GetHistory(ctx context.Context, w config.World, channel int, period time.Duration) ([]LatencyReading, error) {
	since := time.Now().Add(-period).UnixMilli()

	rows, err := s.db.QueryContext(ctx,
		`SELECT recorded_at, latency_ms
		 FROM latency_history
		 WHERE world = ? AND channel = ? AND recorded_at >= ?
		 ORDER BY recorded_at ASC`,
		string(w), channel, since,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	points := []LatencyReading{}
	for rows.Next() {
		var p LatencyReading
		if err := rows.Scan(&p.Timestamp, &p.LatencyMs); err != nil {
			return nil, err
		}
		points = append(points, p)
	}
	return points, rows.Err()
}
