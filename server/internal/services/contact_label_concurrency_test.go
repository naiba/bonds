package services

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

type assignByNameTestCaller struct{}

// runPausedAssignByNamePair pauses the first AssignByName right after the
// statement matched by pauseAfter, starts the second one while the first still
// holds its transaction, and only then lets the first commit. On PostgreSQL it
// also proves the second request is blocked on a lock (waitingQuery) before
// releasing the first, so the interleaving is deterministic instead of timing
// dependent. SQLite tests use a single connection, so the second request
// cannot start its transaction until the first commits.
func runPausedAssignByNamePair(
	t *testing.T,
	db *gorm.DB,
	registerPause func(name string, pause func(tx *gorm.DB)) error,
	removePause func(name string),
	waitingQuery string,
	first, second func(svc *ContactLabelService) (*dto.AssignContactLabelByNameResponse, error),
) (*dto.AssignContactLabelByNameResponse, *dto.AssignContactLabelByNameResponse) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	paused, resume := make(chan struct{}), make(chan struct{})
	var pausedOnce atomic.Bool
	const hook = "contact_label:pause_assign_by_name"
	if err := registerPause(hook, func(tx *gorm.DB) {
		if tx.Statement.Context.Value(assignByNameTestCaller{}) != "first" || !pausedOnce.CompareAndSwap(false, true) {
			return
		}
		close(paused)
		select {
		case <-resume:
		case <-ctx.Done():
			tx.AddError(ctx.Err())
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer removePause(hook)

	type outcome struct {
		resp *dto.AssignContactLabelByNameResponse
		err  error
	}
	callerService := func(name string) *ContactLabelService {
		return NewContactLabelService(db.WithContext(context.WithValue(ctx, assignByNameTestCaller{}, name)))
	}
	firstDone, secondDone := make(chan outcome, 1), make(chan outcome, 1)
	go func() {
		resp, err := first(callerService("first"))
		firstDone <- outcome{resp, err}
	}()
	select {
	case <-paused:
	case res := <-firstDone:
		t.Fatalf("first request finished without reaching the pause point: %+v %v", res.resp, res.err)
	case <-ctx.Done():
		t.Fatal("first request did not reach the pause point")
	}
	go func() {
		resp, err := second(callerService("second"))
		secondDone <- outcome{resp, err}
	}()

	if db.Dialector.Name() == "postgres" {
		waiting := false
		for !waiting && ctx.Err() == nil {
			var count int64
			if err := db.Raw(
				"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE ?",
				"%"+waitingQuery+"%",
			).Scan(&count).Error; err != nil {
				close(resume)
				t.Fatal(err)
			}
			waiting = count > 0
			select {
			case res := <-secondDone:
				close(resume)
				t.Fatalf("second request finished while the first transaction was still open: %+v %v", res.resp, res.err)
			case <-time.After(10 * time.Millisecond):
			}
		}
		if !waiting {
			close(resume)
			t.Fatal("second request never waited on the first transaction's lock")
		}
	}
	close(resume)
	firstRes, secondRes := <-firstDone, <-secondDone
	if firstRes.err != nil || secondRes.err != nil {
		t.Fatalf("concurrent AssignByName failed: first=%v second=%v", firstRes.err, secondRes.err)
	}
	return firstRes.resp, secondRes.resp
}

func countRowsWhere(t *testing.T, db *gorm.DB, model any, column, value string) int64 {
	t.Helper()
	var count int64
	if err := db.Model(model).Where(column+" = ?", value).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

// Two contacts get the same brand-new label name at the same time. The second
// INSERT ... ON CONFLICT DO NOTHING must wait for the first one's uncommitted
// row and then converge on it, instead of failing on the unique slug index or
// creating a second label.
func TestContactLabelAssignByNameConcurrentNewNameAcrossContactsCreatesOneLabel(t *testing.T) {
	_, firstContactID, vaultID, db := setupContactLabelTest(t)
	var member models.UserVault
	if err := db.Where("vault_id = ?", vaultID).First(&member).Error; err != nil {
		t.Fatal(err)
	}
	secondContact, err := NewContactService(db).CreateContact(vaultID, member.UserID, dto.CreateContactRequest{FirstName: "Jane"})
	if err != nil {
		t.Fatal(err)
	}
	labelsBefore := countRowsWhere(t, db, &models.Label{}, "vault_id", vaultID)
	request := dto.AssignContactLabelByNameRequest{Name: "Climbing buddies"}

	first, second := runPausedAssignByNamePair(t, db,
		func(name string, pause func(tx *gorm.DB)) error {
			return db.Callback().Create().After("gorm:create").Register(name, func(tx *gorm.DB) {
				if tx.Statement.Table == "labels" {
					pause(tx)
				}
			})
		},
		func(name string) { db.Callback().Create().Remove(name) },
		"INSERT INTO \"labels\"",
		func(s *ContactLabelService) (*dto.AssignContactLabelByNameResponse, error) {
			return s.AssignByName(firstContactID, vaultID, request)
		},
		func(s *ContactLabelService) (*dto.AssignContactLabelByNameResponse, error) {
			return s.AssignByName(secondContact.ID, vaultID, request)
		},
	)

	if first.LabelID == 0 || first.LabelID != second.LabelID {
		t.Fatalf("requests resolved different labels: first=%+v second=%+v", first, second)
	}
	if !first.LabelCreated || second.LabelCreated {
		t.Fatalf("exactly the first request must report label_created: first=%+v second=%+v", first, second)
	}
	if first.AlreadyAssigned || second.AlreadyAssigned {
		t.Fatalf("each contact gets a new assignment: first=%+v second=%+v", first, second)
	}
	if got := countRowsWhere(t, db, &models.Label{}, "vault_id", vaultID); got != labelsBefore+1 {
		t.Fatalf("labels: want %d, got %d", labelsBefore+1, got)
	}
	for _, contactID := range []string{firstContactID, secondContact.ID} {
		if got := countRowsWhere(t, db, &models.ContactLabel{}, "contact_id", contactID); got != 1 {
			t.Fatalf("contact %s assignments: want 1, got %d", contactID, got)
		}
	}
}

// The same contact gets the same new name twice at the same time. The contact
// row lock makes the second request wait until the first commits, so it sees
// the label and the assignment and reports already_assigned instead of adding
// a duplicate contact_labels row.
func TestContactLabelAssignByNameConcurrentSameContactAssignsOnce(t *testing.T) {
	_, contactID, vaultID, db := setupContactLabelTest(t)
	labelsBefore := countRowsWhere(t, db, &models.Label{}, "vault_id", vaultID)
	request := dto.AssignContactLabelByNameRequest{Name: "Book club"}
	assign := func(s *ContactLabelService) (*dto.AssignContactLabelByNameResponse, error) {
		return s.AssignByName(contactID, vaultID, request)
	}

	first, second := runPausedAssignByNamePair(t, db,
		func(name string, pause func(tx *gorm.DB)) error {
			return db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
				// Pause right after lockContactsBelongToVault took the row lock.
				if tx.Statement.Table == "contacts" {
					pause(tx)
				}
			})
		},
		func(name string) { db.Callback().Query().Remove(name) },
		"FOR UPDATE",
		assign, assign,
	)

	if !first.LabelCreated || first.AlreadyAssigned {
		t.Fatalf("first request must create and assign: %+v", first)
	}
	if second.LabelCreated || !second.AlreadyAssigned || second.ID != first.ID || second.LabelID != first.LabelID {
		t.Fatalf("second request must report the first assignment %d: %+v", first.ID, second)
	}
	if got := countRowsWhere(t, db, &models.Label{}, "vault_id", vaultID); got != labelsBefore+1 {
		t.Fatalf("labels: want %d, got %d", labelsBefore+1, got)
	}
	if got := countRowsWhere(t, db, &models.ContactLabel{}, "contact_id", contactID); got != 1 {
		t.Fatalf("assignments: want 1, got %d", got)
	}
}
