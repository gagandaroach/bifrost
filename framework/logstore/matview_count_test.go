package logstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// insertCountTestLog inserts a minimal log row at the given timestamp for the
// hybrid-count boundary tests.
func insertCountTestLog(t *testing.T, db *gorm.DB, ts time.Time, status string) {
	t.Helper()
	err := db.Exec(`
		INSERT INTO logs (id, timestamp, object_type, provider, model, status,
			created_at, latency, cost, prompt_tokens, completion_tokens, total_tokens)
		VALUES (?, ?, 'chat_completion', 'openai', 'gpt-4', ?, ?, 100, 0.01, 10, 5, 15)
	`, uuid.New().String(), ts, status, ts).Error
	require.NoError(t, err, "failed to insert count test log")
}

// TestSearchLogsMatViewCountMatchesRawRange is the regression test for
// https://github.com/maximhq/bifrost/issues/5329: for matview-eligible windows
// (>= 24h), pagination total_count came from mv_logs_hourly with predicates
// that rounded both boundaries out to full hour buckets, counting logs the
// exact-range row list can never page to. The hybrid count must match the
// number of terminal logs strictly within [StartTime, EndTime].
//
// The expectations hold regardless of the server's session TimeZone (which
// shifts the date_trunc('hour') bucket grid — e.g. Asia/Kolkata puts buckets
// on :30 UTC boundaries): the hybrid count does all grid arithmetic in SQL.
func TestSearchLogsMatViewCountMatchesRawRange(t *testing.T) {
	store, db := setupPerfTestDB(t)
	ctx := context.Background()

	day := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	start := day.Add(10*time.Hour + 30*time.Minute) // 10:30, mid-hour
	end := day.Add(35*time.Hour + 45*time.Minute)   // next day 11:45 (25h15m window)

	insertCountTestLog(t, db, day.Add(10*time.Hour+15*time.Minute), "success")   // before start -> excluded
	insertCountTestLog(t, db, day.Add(10*time.Hour+45*time.Minute), "success")   // just after start -> counted
	insertCountTestLog(t, db, day.Add(18*time.Hour), "success")                  // interior -> counted
	insertCountTestLog(t, db, day.Add(35*time.Hour), "success")                  // near end, in range -> counted
	insertCountTestLog(t, db, day.Add(35*time.Hour+30*time.Minute), "error")     // just before end -> counted
	insertCountTestLog(t, db, day.Add(35*time.Hour+50*time.Minute), "success")   // after end -> excluded
	insertCountTestLog(t, db, day.Add(18*time.Hour+5*time.Minute), "processing") // non-terminal -> excluded from count on both halves

	refreshTestMatViews(t, db)
	store.matViewsReady.Store(true) // force the matview count path

	filters := SearchFilters{StartTime: &start, EndTime: &end}
	require.True(t, store.canUseMatViewForFreshAggregate(filters), "window must take the matview count path")

	result, err := store.SearchLogs(ctx, filters, PaginationOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, int64(4), result.Pagination.TotalCount,
		"total_count must only include terminal logs inside [start, end]")

	// Hour-aligned end: nothing after end may be counted (the old `hour <= end`
	// predicate included the entire bucket starting exactly at end), while a
	// log exactly at end stays included.
	alignedEnd := day.Add(35 * time.Hour) // next day 11:00
	filters = SearchFilters{StartTime: &start, EndTime: &alignedEnd}
	require.True(t, store.canUseMatViewForFreshAggregate(filters))

	result, err = store.SearchLogs(ctx, filters, PaginationOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, int64(3), result.Pagination.TotalCount,
		"hour-aligned end must include a log exactly at end but nothing after it")

	// Hour-aligned start: everything at-or-after start is counted, including
	// the 10:15 log that the mid-hour start above excluded.
	alignedStart := day.Add(10 * time.Hour) // 10:00
	filters = SearchFilters{StartTime: &alignedStart, EndTime: &end}
	require.True(t, store.canUseMatViewForFreshAggregate(filters))

	result, err = store.SearchLogs(ctx, filters, PaginationOptions{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, int64(5), result.Pagination.TotalCount,
		"hour-aligned start must count everything from start onward")
}
