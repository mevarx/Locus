package store

import (
	"context"
	"fmt"
	"time"
)

// ThreadSummary describes a conversation session stored in SQLite.
type ThreadSummary struct {
	ThreadID     string    `json:"thread_id"`
	MessageCount int       `json:"message_count"`
	LastAt       time.Time `json:"last_at"`
	Preview      string    `json:"preview,omitempty"`
}

// ListThreads returns all known sessions ordered by most recent activity first.
func (s *Store) ListThreads(ctx context.Context, limit int) ([]ThreadSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			m.thread_id,
			COUNT(*) AS msg_count,
			MAX(m.created_at) AS last_at,
			COALESCE((
				SELECT m2.content
				FROM messages m2
				WHERE m2.thread_id = m.thread_id AND m2.role = 'user'
				ORDER BY m2.created_at ASC
				LIMIT 1
			), '') AS preview
		FROM messages m
		GROUP BY m.thread_id
		ORDER BY last_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list threads: %w", err)
	}
	defer rows.Close()

	out := make([]ThreadSummary, 0)
	for rows.Next() {
		var ts ThreadSummary
		var lastRaw any
		if err := rows.Scan(&ts.ThreadID, &ts.MessageCount, &lastRaw, &ts.Preview); err != nil {
			return nil, fmt.Errorf("scan thread: %w", err)
		}
		ts.LastAt = parseTime(lastRaw)
		if len(ts.Preview) > 80 {
			ts.Preview = ts.Preview[:80] + "…"
		}
		out = append(out, ts)
	}
	return out, rows.Err()
}
