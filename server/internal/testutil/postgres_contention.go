package testutil

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
)

// RunWithLockContention pauses the first operation after its row lock and
// releases it only when PostgreSQL observes the second operation waiting.
func RunWithLockContention(t *testing.T, db *gorm.DB, table, lock string, first, second func() error) {
	t.Helper()
	acquired := make(chan int, 1)
	resume := make(chan struct{})
	var paused atomic.Bool
	const key = "test:observe_row_lock"
	if err := db.Callback().Query().After("gorm:query").Register(key, func(tx *gorm.DB) {
		if tx.Statement.Table != table || !strings.Contains(tx.Statement.SQL.String(), lock) || !paused.CompareAndSwap(false, true) {
			return
		}
		var pid int
		if err := tx.Session(&gorm.Session{NewDB: true}).Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			tx.AddError(err)
			return
		}
		acquired <- pid
		<-resume
	}); err != nil {
		t.Fatal(err)
	}
	defer db.Callback().Query().Remove(key)
	done := make(chan error, 1)
	go func() { done <- first() }()
	var pid int
	select {
	case pid = <-acquired:
	case err := <-done:
		t.Fatalf("did not reach %s lock: %v", table, err)
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatalf("timeout at %s lock: %v", table, <-done)
	}
	other := make(chan error, 1)
	go func() { other <- second() }()
	var waiting bool
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		err = db.Raw("SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)))", pid).Scan(&waiting).Error
		if err != nil || waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(resume)
	a, b := <-done, <-other
	if !waiting && err == nil {
		err = fmt.Errorf("no lock contention observed after locking %s", table)
	}
	if err != nil || a != nil || b != nil {
		t.Fatalf("wait=%v err=%v first=%v second=%v", waiting, err, a, b)
	}
	t.Logf("observed lock contention after locking %s, both operations committed", table)
}
