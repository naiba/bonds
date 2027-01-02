package testutil

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
)

// InterruptDavPublisher fails the next worker lookup outside the business
// transaction. A failed subscription read inside that transaction would
// test rollback, not recovery of a committed edit.
func InterruptDavPublisher(t *testing.T, db *gorm.DB) func() func() {
	t.Helper()
	var armed atomic.Bool
	interrupted := make(chan struct{}, 1)
	if err := db.Callback().Query().Before("gorm:query").Register("test:interrupt_dav_worker", func(tx *gorm.DB) {
		if _, inTransaction := tx.Statement.ConnPool.(gorm.TxCommitter); !inTransaction && tx.Statement.Table == "addressbook_subscriptions" && armed.Swap(false) {
			tx.AddError(errors.New("publisher interrupted after commit"))
			interrupted <- struct{}{}
		}
	}); err != nil {
		t.Fatal(err)
	}
	return func() func() {
		armed.Store(true)
		return func() {
			t.Helper()
			select {
			case <-interrupted:
			case <-time.After(5 * time.Second):
				t.Fatal("publisher did not start")
			}
		}
	}
}
