package services

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type labelBatchLog struct {
	logger.Interface
	statements int
}

func (l *labelBatchLog) Trace(context.Context, time.Time, func() (string, int64), error) {
	l.statements++
}

func TestBulkLabelReservationCost(t *testing.T) {
	_, _, vault, db := setupContactLabelTest(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	label := createTestLabel(t, db, vault)
	contacts := make([]models.Contact, 500)
	for i := range contacts {
		contacts[i].VaultID = vault
	}
	check(db.CreateInBatches(&contacts, 50).Error)
	ids := make([]string, len(contacts))
	for i := range contacts {
		ids[i] = contacts[i].ID
	}
	stats := &labelBatchLog{Interface: db.Logger}
	svc := NewContactLabelService(db.Session(&gorm.Session{Logger: stats}))
	var locked time.Time
	var contender chan error
	var compete bool
	check(db.Callback().Query().After("gorm:after_query").Register("label_batch:locked", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]models.Contact); ok {
			if compete {
				var pid int
				if err := tx.Session(&gorm.Session{NewDB: true, Logger: db.Logger}).Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					tx.AddError(err)
					return
				}
				contender = make(chan error, 1)
				go func() { contender <- db.Exec("SELECT id FROM contacts WHERE id=? FOR UPDATE", ids[0]).Error }()
				if err := waitForReminderLockConflict(db, pid); err != nil {
					tx.AddError(err)
					return
				}
			}
			locked = time.Now()
		}
	}))
	run := func(phase string, want int) {
		t.Helper()
		stats.statements = 0
		locked = time.Time{}
		compete = phase == "replay" && db.Dialector.Name() == "postgres"
		start := time.Now()
		result, err := svc.AddToContacts(vault, label.ID, ids)
		check(err)
		if compete {
			check(<-contender)
			t.Logf("contending writer released %v after confirmed lock wait", time.Since(locked))
		}
		if locked.IsZero() {
			t.Fatal("did not observe contact lock")
		}
		t.Logf("%s new=%d statements=%d duration=%v after-lock=%v", phase, result.LabeledCount, stats.statements, time.Since(start), time.Since(locked))
		// Allow fixed reads and batches of 100 for both associations and orders.
		if result.LabeledCount != want || stats.statements > 16 {
			t.Errorf("%s: unexpected count or per-contact statements", phase)
		}
	}
	run("first", 500)
	run("replay", 0)
	var count int64
	check(db.Model(&models.ContactEditOrder{}).Count(&count).Error)
	if count != 0 {
		t.Fatal("no reservations should mean no orders")
	}
	now := time.Now().UTC().Truncate(time.Second)
	var reservations []models.ContactProfileSubmission
	for i, id := range ids {
		for _, seq := range []int64{1, 2} {
			expires := now.Add(time.Duration(3-seq) * time.Hour)
			if i == 0 {
				expires = now.Add(-time.Hour)
			}
			reservations = append(reservations, models.ContactProfileSubmission{ID: fmt.Sprintf("batch-%d-%d", i, seq), ContactID: id, VaultID: vault, Sequence: int64(i) + seq, ExpiresAt: expires})
		}
	}
	check(db.CreateInBatches(&reservations, 50).Error)
	run("reserved-replay", 0)
	var orders []models.ContactEditOrder
	check(db.Find(&orders).Error)
	if len(orders) != 499 {
		t.Fatalf("orders=%d", len(orders))
	}
	byID := map[string]models.ContactEditOrder{}
	for _, o := range orders {
		byID[o.ContactID] = o
	}
	for i, id := range ids[1:] {
		o := byID[id]
		if o.Sequence != int64(i)+3 || !o.ExpiresAt.Equal(now.Add(2*time.Hour)) || o.Resource != fmt.Sprintf("label:%d", label.ID) {
			t.Fatalf("wrong reservation for contact %d: %+v", i, o)
		}
	}
	check(db.Model(&models.ContactLabel{}).Where("label_id=?", label.ID).Count(&count).Error)
	if count != 500 {
		t.Fatalf("links=%d", count)
	}
}

func TestBulkLabelOrderRollback(t *testing.T) {
	svc, c, v, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, v)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.Create(&models.ContactProfileSubmission{ID: "reservation", ContactID: c, VaultID: v, Sequence: 1, ExpiresAt: time.Now().Add(time.Hour)}).Error)
	interrupted := errors.New("label insert interrupted")
	fail := true
	check(db.Callback().Create().After("gorm:create").Register("label_batch:interrupt", func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "contact_label" {
			tx.AddError(interrupted)
		}
	}))
	if _, err := svc.AddToContacts(v, label.ID, []string{c, c}); !errors.Is(err, interrupted) {
		t.Fatal("missing interruption", err)
	}
	for attempt, want := range []int64{0, 1, 1} {
		if attempt > 0 {
			fail = false
			result, err := NewContactLabelService(db).AddToContacts(v, label.ID, []string{c, c})
			check(err)
			if result.LabeledCount != 2-attempt {
				t.Fatal(result)
			}
		}
		for _, table := range []any{&models.ContactEditOrder{}, &models.ContactLabel{}} {
			var count int64
			check(db.Model(table).Where("contact_id=?", c).Count(&count).Error)
			if count != want {
				t.Fatalf("%T rows=%d want=%d", table, count, want)
			}
		}
	}
}
