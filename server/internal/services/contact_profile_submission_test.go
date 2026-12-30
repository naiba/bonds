package services

import (
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/search"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func profileDateSubmission(id string) dto.UpdateContactRequest {
	day := dto.CreateImportantDateRequest{Label: "Garden Day", Year: new(2028), Month: new(4), Day: new(9), RemindMe: new(true)}
	return dto.UpdateContactRequest{SubmissionID: id, FirstName: "Iris", ImportantDateChanges: &dto.ImportantDateChangesRequest{Create: []dto.CreateImportantDateRequest{day, day}}}
}

type profileIndex struct {
	search.NoopEngine
	calls atomic.Int32
}

func (e *profileIndex) IndexContact(string, string, string, string, string, string) error {
	e.calls.Add(1)
	return nil
}

func TestProfileSubmissionRollbackAndReplay(t *testing.T) {
	f := setupContactDetailPush(t)
	db := f.push.db
	index := &profileIndex{}
	service := func() *ContactService {
		s := NewContactService(db)
		s.SetDavPushService(f.push)
		s.SetSearchService(NewSearchService(index))
		s.SetFeedRecorder(NewFeedRecorder(db))
		return s
	}
	key, err := service().PrepareProfileSubmission(f.contactID, f.vaultID, f.userID, "")
	checkDavPublication(t, err)
	req := profileDateSubmission(key.SubmissionID)
	interrupted := errors.New("interrupted profile readback")
	var failed atomic.Bool
	checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("profile:readback", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]models.ContactImportantDate); ok && tx.RowsAffected == 2 && failed.CompareAndSwap(false, true) {
			tx.AddError(interrupted)
		}
	}))
	write := func() (*dto.UpdateContactResponse, error) {
		return service().UpdateContact(f.contactID, f.vaultID, f.userID, req)
	}
	if got, err := write(); !errors.Is(err, interrupted) || got != nil {
		t.Fatalf("unexpected interrupted response: %+v %v", got, err)
	}
	counts := func(writes int64) {
		t.Helper()
		for _, model := range []any{&models.ContactImportantDate{}, &models.ContactReminder{}, &models.ContactReminderScheduled{}} {
			var count int64
			checkDavPublication(t, db.Model(model).Count(&count).Error)
			if count != 2*writes {
				t.Errorf("%T got %d rows after %d commits", model, count, writes)
			}
		}
		var feeds int64
		checkDavPublication(t, db.Model(&models.ContactFeedItem{}).Where("action = ?", ActionContactUpdated).Count(&feeds).Error)
		if feeds != writes || int64(index.calls.Load()) != writes {
			t.Fatalf("feeds=%d index=%d", feeds, index.calls.Load())
		}
	}
	counts(0)
	var reservation models.ContactProfileSubmission
	checkDavPublication(t, db.Where("id = ?", key.SubmissionID).Take(&reservation).Error)
	if reservation.RequestDigest != nil || len(reservation.CreatedImportantDateIDs) > 0 {
		t.Fatal("rollback consumed reservation")
	}
	f.expectNoPush(t, "profile rollback")
	first, err := write()
	checkDavPublication(t, err)
	f.expectPush(t, "profile commit")
	ids := first.CreatedImportantDateIDs
	if len(ids) != 2 || ids[0] >= ids[1] {
		t.Fatalf("lost ordered identities: %v", ids)
	}
	repeated, err := write()
	checkDavPublication(t, err)
	if !slices.Equal(ids, repeated.CreatedImportantDateIDs) || len(repeated.ImportantDates) != 2 {
		t.Fatal("replay returned different identities")
	}
	req.FirstName = "Other"
	if _, err = write(); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Fatalf("mismatched payload: %v", err)
	}
	counts(1)
	f.expectNoPush(t, "committed replay")
	next, err := service().PrepareProfileSubmission(f.contactID, f.vaultID, f.userID, key.SubmissionID)
	checkDavPublication(t, err)
	if !next.PreviousCommitted || !slices.Equal(ids, next.CreatedImportantDateIDs) {
		t.Fatal("cannot recover lost response")
	}
	req = profileDateSubmission(next.SubmissionID)
	another, err := write()
	checkDavPublication(t, err)
	// Both equal dates are new local rows. Only the first profile save
	// changed the exported name, so its remote receipt must stay current.
	f.expectNoPush(t, "independent equal edit")
	calendarRowCount(t, db.Where("contact_id = ? AND distant_etag = ? AND push_requested = ?", f.contactID, "detail-revision-1", false), &models.ContactSubscriptionState{}, 1)
	counts(2)
	if len(another.CreatedImportantDateIDs) != 2 || another.CreatedImportantDateIDs[0] <= ids[1] {
		t.Fatal("merged independent creations")
	}
}

func TestProfileSubmissionConcurrentSaves(t *testing.T) {
	db := testutil.SetupConcurrentTestDB(t)
	move, contact, vault, destination, user := setupContactMoveWithDB(t, db)
	svc := NewContactService(db)
	first, err := svc.PrepareProfileSubmission(contact, vault, user, "")
	checkDavPublication(t, err)
	req := profileDateSubmission(first.SubmissionID)
	// Both writers have discovered the contact before either acquires
	// the owner lock. The second must read the first writer's receipt.
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("profile:discovery", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*models.Contact); ok && calls.Add(1) <= 2 {
			ready <- struct{}{}
			<-release
		}
	}))
	type result struct {
		got *dto.UpdateContactResponse
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			got, err := NewContactService(db).UpdateContact(contact, vault, user, req)
			results <- result{got, err}
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("writers missed discovery")
		}
	}
	close(release)
	a, b := <-results, <-results
	checkDavPublication(t, a.err)
	checkDavPublication(t, b.err)
	if len(a.got.CreatedImportantDateIDs) != 2 || !slices.Equal(a.got.CreatedImportantDateIDs, b.got.CreatedImportantDateIDs) {
		t.Fatal("concurrent saves created different rows")
	}
	var rows int64
	checkDavPublication(t, db.Model(&models.ContactReminderScheduled{}).Count(&rows).Error)
	if rows != 2 {
		t.Fatalf("active schedules=%d", rows)
	}
	changeRole := func(role int) {
		checkDavPublication(t, db.Model(&models.UserVault{}).Where("vault_id = ? AND user_id = ?", vault, user).Update("permission", role).Error)
	}
	changeRole(models.PermissionViewer)
	if _, err = svc.UpdateContact(contact, vault, user, req); !errors.Is(err, ErrInsufficientPerm) {
		t.Fatalf("viewer replay: %v", err)
	}
	if _, err = svc.PrepareProfileSubmission(contact, vault, user, first.SubmissionID); !errors.Is(err, ErrInsufficientPerm) {
		t.Fatalf("viewer resolution: %v", err)
	}
	changeRole(models.PermissionManager)
	_, err = move.Move(contact, vault, destination, user)
	checkDavPublication(t, err)
	if _, err = svc.UpdateContact(contact, vault, user, req); !errors.Is(err, ErrContactNotFound) {
		t.Fatalf("former owner: %v", err)
	}
	if _, err = svc.UpdateContact(contact, destination, user, req); !errors.Is(err, ErrProfileSubmissionConflict) {
		t.Fatalf("different vault: %v", err)
	}
}

func TestProfileSubmissionDelivery(t *testing.T) {
	for _, mode := range []string{"unchanged", "change", "remove", "late"} {
		t.Run(mode, func(t *testing.T) {
			svc, vault, user, _ := setupContactTest(t)
			c, err := svc.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Iris"})
			checkDavPublication(t, err)
			prepare := func(t *testing.T, previous string) *dto.ProfileSubmissionResponse {
				result, err := svc.PrepareProfileSubmission(c.ID, vault, user, previous)
				checkDavPublication(t, err)
				return result
			}
			write := func(t *testing.T, req dto.UpdateContactRequest) []uint {
				result, err := NewContactService(svc.db).UpdateContact(c.ID, vault, user, req)
				checkDavPublication(t, err)
				return result.CreatedImportantDateIDs
			}
			key := prepare(t, "").SubmissionID
			checkDavPublication(t, svc.db.Model(&models.ContactProfileSubmission{}).Where("id = ?", key).UpdateColumn("expires_at", time.Now().UTC()).Error)
			prepare(t, "")
			if _, err := svc.UpdateContact(c.ID, vault, user, profileDateSubmission(key)); !errors.Is(err, ErrProfileSubmissionConflict) {
				t.Fatalf("expired key reused: %v", err)
			}
			atReminderTime(t, "2028-01-01 10:00", func(t *testing.T) {
				key := prepare(t, "").SubmissionID
				req := profileDateSubmission(key)
				req.ImportantDateChanges.Create = req.ImportantDateChanges.Create[:1]
				if mode != "late" {
					ids := write(t, req)
					if len(ids) != 1 || !slices.Equal(ids, write(t, req)) {
						t.Fatal("changed row on replay")
					}
					if mode == "unchanged" {
						return
					}
				}
				next := prepare(t, key)
				// A lost resolution response must also be repeatable.
				again := prepare(t, key)
				if next.PreviousCommitted != (mode != "late") || next.PreviousCommitted != again.PreviousCommitted || !slices.Equal(next.CreatedImportantDateIDs, again.CreatedImportantDateIDs) {
					t.Fatal("unstable resolution")
				}
				latest := profileDateSubmission(again.SubmissionID)
				change := dto.UpdateImportantDateRequest(req.ImportantDateChanges.Create[0])
				change.Day = new(10)
				changes := &dto.ImportantDateChangesRequest{}
				switch mode {
				case "late":
					changes.Create = []dto.CreateImportantDateRequest{dto.CreateImportantDateRequest(change)}
				case "change":
					changes.Update = []dto.UpdateImportantDateWithIDRequest{{ID: next.CreatedImportantDateIDs[0], ImportantDate: change}}
				case "remove":
					changes.Delete = next.CreatedImportantDateIDs
				}
				latest.ImportantDateChanges = changes
				write(t, latest)
				write(t, latest)
				if mode == "late" {
					if _, err := svc.UpdateContact(c.ID, vault, user, req); !errors.Is(err, ErrProfileSubmissionConflict) {
						t.Fatalf("late write: %v", err)
					}
				} else if !slices.Equal(write(t, req), next.CreatedImportantDateIDs) {
					t.Fatal("lost earlier committed receipt")
				}
			})
			mail := &mockMailer{}
			for _, instant := range []string{"2028-04-09 12:00", "2028-04-10 12:00"} {
				atReminderTime(t, instant, func(t *testing.T) {
					for range 2 {
						NewReminderSchedulerService(svc.db, mail, nil).ProcessDueReminders()
					}
					want := 0
					if mode == "unchanged" || mode != "remove" && instant == "2028-04-10 12:00" {
						want = 1
					}
					if len(mail.calls) != want {
						t.Fatalf("%s at %s: %d deliveries, want %d", mode, instant, len(mail.calls), want)
					}
					t.Logf("%s cumulative deliveries=%d", instant, len(mail.calls))
				})
			}
		})
	}
}

// A successful save must remain recoverable after the introducer has
// moved out. A new write must still enforce ownership of the association.
func TestProfileSubmissionAfterIntroducerMove(t *testing.T) {
	move, contact, vault, destination, user := setupContactMoveTest(t)
	svc := NewContactService(move.db)
	introducer, err := svc.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Rose"})
	checkDavPublication(t, err)
	key, err := svc.PrepareProfileSubmission(contact, vault, user, "")
	checkDavPublication(t, err)
	req := profileDateSubmission(key.SubmissionID)
	req.FirstMetThroughContactID = &introducer.ID
	committed, err := svc.UpdateContact(contact, vault, user, req)
	checkDavPublication(t, err)
	_, err = move.Move(introducer.ID, vault, destination, user)
	checkDavPublication(t, err)
	replay, err := NewContactService(move.db).UpdateContact(contact, vault, user, req)
	if err != nil || !slices.Equal(replay.CreatedImportantDateIDs, committed.CreatedImportantDateIDs) || len(replay.CreatedImportantDateIDs) != 2 || replay.FirstMetThroughContactID != nil {
		t.Errorf("missing committed receipt after introducer moved: %+v %v", replay, err)
	}
	next, err := svc.PrepareProfileSubmission(contact, vault, user, "")
	checkDavPublication(t, err)
	req.SubmissionID = next.SubmissionID
	if _, err = svc.UpdateContact(contact, vault, user, req); !errors.Is(err, ErrContactNotFound) {
		t.Fatalf("invalid new reference accepted: %v", err)
	}
	for _, invalid := range []string{"", " " + contact} {
		req.FirstMetThroughContactID = &invalid
		if _, err = svc.UpdateContact(contact, vault, user, req); !errors.Is(err, ErrContactNotFound) {
			t.Errorf("invalid reference %q: %v", invalid, err)
		}
	}
	var count int64
	checkDavPublication(t, move.db.Model(&models.ContactReminderScheduled{}).Where("triggered_at IS NULL").Count(&count).Error)
	if count != 2 {
		t.Fatalf("scheduled rows=%d", count)
	}
}

func TestFirstMeetingSemanticEditOrder(t *testing.T) {
	svc, vault, user, _ := setupContactTest(t)
	day := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	at := day.In(time.FixedZone("", 8*3600))
	c, e := svc.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Willow", FirstMetAt: &day})
	checkDavPublication(t, e)
	reserve := func(value *time.Time) dto.UpdateContactRequest {
		key, err := svc.PrepareProfileSubmission(c.ID, vault, user, "")
		checkDavPublication(t, err)
		return dto.UpdateContactRequest{SubmissionID: key.SubmissionID, ChangedFields: &[]string{"first_met_at"}, FirstMetAt: value}
	}
	old, newer := reserve(&day), reserve(&at)
	index := &profileIndex{}
	svc.SetSearchService(NewSearchService(index))
	save := func(req dto.UpdateContactRequest) (*dto.UpdateContactResponse, error) {
		return svc.UpdateContact(c.ID, vault, user, req)
	}
	_, e = save(newer)
	checkDavPublication(t, e)
	if _, e = save(old); !errors.Is(e, ErrProfileSubmissionConflict) {
		t.Fatalf("stale semantic edit: %v", e)
	}
	replay, e := save(newer)
	checkDavPublication(t, e)
	newer.FirstMetAt = &day
	if _, e = save(newer); !errors.Is(e, ErrProfileSubmissionConflict) {
		t.Fatalf("different meaning under same submission: %v", e)
	}
	if index.calls.Load() != 1 || replay.FirstMetIsInstant == nil || !*replay.FirstMetIsInstant || !replay.FirstMetAt.Equal(day) {
		t.Fatalf("replayed writes=%d first meeting=%+v", index.calls.Load(), replay)
	}
}
