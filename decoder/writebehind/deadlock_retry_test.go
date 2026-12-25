package writebehind

import (
	"cmp"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"golbat/db"
	"golbat/stats_collector"
)

// flushAttempts runs one Flush against a FlushFunc that returns errs[i] on
// attempt i (nil once errs runs out) and reports how many attempts were made.
func flushAttempts(t *testing.T, errs ...error) int {
	t.Helper()
	attempts := 0
	q := NewTypedQueue(TypedQueueConfig[string, testData]{
		Name:         "test",
		BatchSize:    50,
		BatchTimeout: 100 * time.Millisecond,
		Db:           db.DbDetails{},
		Stats:        stats_collector.NewNoopStatsCollector(),
		FlushFunc: func(ctx context.Context, db db.DbDetails, entries []testData) error {
			attempts++
			if attempts <= len(errs) {
				return errs[attempts-1]
			}
			return nil
		},
		KeyFunc:    func(d testData) string { return d.key },
		KeyCompare: cmp.Compare[string],
	})
	q.Enqueue(testData{key: "k"}, true, 0)
	q.Flush(context.Background())
	return attempts
}

func TestFlushRetriesDeadlock(t *testing.T) {
	deadlock := &mysql.MySQLError{Number: mysqlDeadlock, Message: "Deadlock found"}

	t.Run("bare deadlock is retried", func(t *testing.T) {
		if got := flushAttempts(t, deadlock, deadlock); got != 3 {
			t.Errorf("attempts = %d, want 3 (two deadlocks then success)", got)
		}
	})

	// The retry must not depend on the flush path returning the driver error
	// unwrapped.
	t.Run("wrapped deadlock is retried", func(t *testing.T) {
		wrapped := fmt.Errorf("flush pokemon: %w", deadlock)
		if got := flushAttempts(t, wrapped); got != 2 {
			t.Errorf("attempts = %d, want 2 (one wrapped deadlock then success)", got)
		}
	})

	t.Run("retries are bounded", func(t *testing.T) {
		errs := make([]error, deadlockRetries+5)
		for i := range errs {
			errs[i] = deadlock
		}
		if got := flushAttempts(t, errs...); got != deadlockRetries+1 {
			t.Errorf("attempts = %d, want %d", got, deadlockRetries+1)
		}
	})

	t.Run("other MySQL errors are not retried", func(t *testing.T) {
		dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry"}
		if got := flushAttempts(t, dup); got != 1 {
			t.Errorf("attempts = %d, want 1", got)
		}
	})
}
