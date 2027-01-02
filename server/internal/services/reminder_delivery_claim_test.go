package services

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

// Reserve a separate PostgreSQL connection for the first scheduler. SQLite
// tests share their single in-memory connection between two service instances.
func withBirthdaySchedulers(t *testing.T, ctx importantDateTestCtx, check func(*testing.T, *gorm.DB)) {
	t.Helper()
	run := func(first *gorm.DB) error {
		first = first.Session(&gorm.Session{NewDB: true})
		if first.Dialector.Name() == "postgres" {
			// Open both connections outside the virtual clock so pgx
			// can also close their timers during real-time cleanup.
			var a, b int
			if err := first.Raw("SELECT pg_backend_pid()").Scan(&a).Error; err != nil {
				return err
			}
			if err := ctx.db.Raw("SELECT pg_backend_pid()").Scan(&b).Error; err != nil {
				return err
			}
			if a == b {
				t.Fatal("schedulers share a connection")
			}
		}
		atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
			check(t, first)
		})
		return nil
	}
	if ctx.db.Dialector.Name() == "postgres" {
		if err := ctx.db.Connection(run); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := run(ctx.db); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReminderDeliveryAcrossReplicas(t *testing.T) {
	for _, scenario := range []string{"slow", "failure", "second_channel", "rebuild"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			withBirthdaySchedulers(t, ctx, func(t *testing.T, first *gorm.DB) {
				checkBirthdayDeliveryAcrossReplicas(t, ctx, first, scenario)
			})
		})
	}
}

func checkBirthdayDeliveryAcrossReplicas(t *testing.T, ctx importantDateTestCtx, first *gorm.DB, scenario string) {
	t.Helper()
	ch := reminderChannelForTest(t, ctx)
	channels := []models.UserNotificationChannel{ch}
	if scenario == "second_channel" {
		other := addEveningChannel(t, ctx)
		if err := ctx.db.Model(&other).Update("preferred_time", "09:01").Error; err != nil {
			t.Fatal(err)
		}
		channels = append(channels, other)
	}
	id := decemberBirthdayReminder(t, ctx)
	logs := func(channelID uint) []dto.NotificationLogResponse {
		t.Helper()
		got, err := NewNotificationService(ctx.db).ListLogs(channelID, ctx.userID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	second := &mockMailer{}
	replica := NewReminderSchedulerService(ctx.db, second, nil)
	slow := &preferenceChangeMailer{change: func() {
		if scenario == "rebuild" {
			if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{
				Content: ch.Content, PreferredTime: "09:01",
			}); err != nil {
				t.Fatal(err)
			}
		}
		// The next cron invocation starts before the first provider returns.
		time.Sleep(time.Minute)
		replica.ProcessDueReminders()
		if len(second.calls) != len(channels)-1 || (len(second.calls) == 1 && second.calls[0].To != channels[1].Content) {
			t.Errorf("concurrent sends=%d, want only the %d other channels", len(second.calls), len(channels)-1)
		}
		if got := logs(ch.ID); len(got) != 0 {
			t.Errorf("slow channel has %d premature receipts", len(got))
		}
	}}
	if scenario == "failure" {
		slow.sendErr = errors.New("provider unavailable")
	}
	time.Sleep(time.Hour)
	NewReminderSchedulerService(first, slow, nil).ProcessDueReminders()
	if len(slow.calls) != 1 || slow.calls[0].To != ch.Content || !strings.Contains(slow.calls[0].Body, "2026-12-19") {
		t.Fatalf("expected one birthday attempt on the first channel, got %+v", slow.calls)
	}
	if slow.sendErr != nil {
		got := logs(ch.ID)
		if len(got) != 1 || got[0].Error != slow.sendErr.Error() || reminderChannelForTest(t, ctx).Fails != 1 {
			t.Fatalf("failed attempt was not retained for retry: %+v", got)
		}
	}
	for range 2 {
		time.Sleep(time.Minute)
		replica.ProcessDueReminders()
	}
	attempts := append(slow.calls, second.calls...)
	if slow.sendErr != nil {
		attempts = second.calls
	}
	if len(attempts) != len(channels) {
		t.Errorf("successful sends=%d, want %d", len(attempts), len(channels))
	}
	var tracked models.ContactReminder
	if err := ctx.db.First(&tracked, id).Error; err != nil || tracked.NumberTimesTriggered != len(channels) || tracked.LastTriggeredAt == nil {
		t.Errorf("trigger count=%d, last=%v: %v", tracked.NumberTimesTriggered, tracked.LastTriggeredAt, err)
	}
	for i, channel := range channels {
		wantLogs := 1
		if i == 0 && slow.sendErr != nil {
			wantLogs++
		}
		got := logs(channel.ID)
		if len(got) != wantLogs || got[0].Error != "" || len(attempts) <= i || attempts[i].To != channel.Content ||
			got[0].SubjectLine != attempts[i].Subject || got[0].Payload != attempts[i].Body {
			t.Errorf("channel %d receipts do not match provider calls: %+v", channel.ID, got)
		}
		var rows []models.ContactReminderScheduled
		if err := ctx.db.Where("contact_reminder_id = ? AND user_notification_channel_id = ?", id, channel.ID).Order("scheduled_at").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		next := "2027-12-19 09:00"
		if scenario == "rebuild" || i == 1 {
			next = "2027-12-19 09:01"
		}
		if len(rows) != 2 || rows[0].TriggeredAt == nil || ptrToStr(rows[0].StartDate) != "2026-12-19" ||
			rows[1].TriggeredAt != nil || rows[1].ScheduledAt.UTC().Format("2006-01-02 15:04") != next {
			t.Errorf("channel %d expected one delivered birthday and one pending at %s, got %d rows", channel.ID, next, len(rows))
		}
	}
	var claims int64
	if err := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Count(&claims).Error; err != nil || claims != 0 {
		t.Errorf("claims after receipt=%d: %v", claims, err)
	}
	if reminderChannelForTest(t, ctx).Fails != 0 {
		t.Error("successful retry did not reset failures")
	}
}

// synctest controls the sender, not the database clock. Move only the
// scheduler's persisted observation and require it to have actually run.
func ageReminderObservation(t *testing.T, db *gorm.DB, reminderID uint, seconds int) {
	t.Helper()
	clock := fmt.Sprintf("datetime('now', '-%d seconds')", seconds)
	if db.Dialector.Name() == "postgres" {
		clock = fmt.Sprintf("CURRENT_TIMESTAMP - INTERVAL '%d seconds'", seconds)
	}
	aged := db.Model(&models.ContactReminderDeliveryClaim{}).
		Where("contact_reminder_id = ? AND receipt IS NULL AND unresponsive_since IS NOT NULL", reminderID).
		UpdateColumn("unresponsive_since", gorm.Expr(clock))
	if aged.Error != nil || aged.RowsAffected != 1 {
		t.Fatalf("expected one observed claim, got %d: %v", aged.RowsAffected, aged.Error)
	}
}

func TestReminderDeliveryClaimUpgrade(t *testing.T) {
	db := testutil.SetupTestDB(t)
	// An unconfirmed send and a late receipt may share a reminder and channel.
	claim := models.ContactReminderDeliveryClaim{ContactReminderID: 1, UserNotificationChannelID: 1}
	confirmed := claim
	confirmed.Receipt = new(`{"ScheduleID":1}`)
	for _, row := range []*models.ContactReminderDeliveryClaim{&claim, &confirmed} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Migrator().DropColumn(&claim, "UnresponsiveSince"); err != nil {
		t.Fatal(err)
	}
	if db.Migrator().HasColumn(&claim, "UnresponsiveSince") {
		t.Fatal("legacy schema still contains the observation column")
	}
	for range 2 {
		if err := database.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		var rows []models.ContactReminderDeliveryClaim
		err := db.Select("id, heartbeat_at, unresponsive_since, receipt").Order("id").Find(&rows).Error
		if err != nil || len(rows) != 2 || !rows[0].HeartbeatAt.Equal(claim.HeartbeatAt) ||
			rows[0].ID != claim.ID || rows[0].Receipt != nil || rows[0].UnresponsiveSince != nil ||
			rows[1].ID != confirmed.ID || rows[1].Receipt == nil || *rows[1].Receipt != *confirmed.Receipt ||
			rows[1].UnresponsiveSince != nil || !db.Migrator().HasIndex(&claim, "idx_reminder_delivery_claim") {
			t.Fatalf("upgrade changed in-flight deliveries: %+v %v", rows, err)
		}
	}
}

func TestReminderDeliveryClaimRecovery(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		id := decemberBirthdayReminder(t, ctx)
		ch := reminderChannelForTest(t, ctx)
		// Simulate termination between claiming the birthday and sending it.
		owner := models.ContactReminderDeliveryClaim{ContactReminderID: id, UserNotificationChannelID: ch.ID}
		if err := ctx.db.Create(&owner).Error; err != nil {
			t.Fatal(err)
		}
		m := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, m, nil)
		time.Sleep(time.Hour)
		scheduler.ProcessDueReminders()
		if len(m.calls) != 0 || onlyPendingReminder(t, ctx, id).DueSince != nil {
			t.Fatal("a second instance started a claimed delivery")
		}
		// The database clock is independent of the scheduler's virtual clock.
		if err := ctx.db.Model(&owner).Update("heartbeat_at", time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).Error; err != nil {
			t.Fatal(err)
		}
		scheduler.ProcessDueReminders()
		ageReminderObservation(t, ctx.db, id, 60)
		// Neither a second replica nor a closely spaced scan can skip
		// the grace period or push its beginning forward.
		var before, after models.ContactReminderDeliveryClaim
		if err := ctx.db.First(&before, owner.ID).Error; err != nil || before.UnresponsiveSince == nil {
			t.Fatalf("missing observation: %v", err)
		}
		NewReminderSchedulerService(ctx.db, m, nil).ProcessDueReminders()
		if err := ctx.db.First(&after, owner.ID).Error; err != nil || after.UnresponsiveSince == nil ||
			!after.UnresponsiveSince.Equal(*before.UnresponsiveSince) || len(m.calls) != 0 {
			t.Fatalf("premature takeover or observation reset: sends=%d err=%v", len(m.calls), err)
		}
		ageReminderObservation(t, ctx.db, id, 90)
		for range 2 {
			time.Sleep(time.Minute)
			scheduler.ProcessDueReminders()
		}
		logs, err := NewNotificationService(ctx.db).ListLogs(ch.ID, ctx.userID)
		if err != nil || len(m.calls) != 1 || len(logs) != 1 || logs[0].Error != "" || logs[0].Payload != m.calls[0].Body {
			t.Fatalf("recovered sends=%d logs=%+v: %v", len(m.calls), logs, err)
		}
		if next := onlyPendingReminder(t, ctx, id); ptrToStr(next.StartDate) != "2027-12-19" {
			t.Fatal("recovery did not advance exactly once")
		}
		var count int64
		if err := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("abandoned claims=%d: %v", count, err)
		}
	})
}

func TestReminderDeliveryClaimRenewal(t *testing.T) {
	ctx := setupImportantDateTest(t)
	// Register callbacks before the renewal goroutine can read them.
	// Only the atomic outage flag changes while the claim is live.
	outage := interruptReminderConfirmation(t, ctx)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		id := decemberBirthdayReminder(t, ctx)
		row := onlyPendingReminder(t, ctx, id)
		claim, err := claimReminderDelivery(ctx.db, &row)
		if err != nil || claim == nil {
			t.Fatalf("claim: %v", err)
		}
		defer claim.release()
		for range 4 {
			// Force recovery to win unless the live sender refreshes its timestamp.
			if err := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Where("id = ?", claim.id).
				Update("heartbeat_at", time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).Error; err != nil {
				t.Fatal(err)
			}
			if err := releaseAbandonedDeliveries(ctx.db); err != nil {
				t.Fatal(err)
			}
			ageReminderObservation(t, ctx.db, id, 60)
			time.Sleep(61 * time.Second)
			if err := releaseAbandonedDeliveries(ctx.db); err != nil {
				t.Fatal(err)
			}
			var owner models.ContactReminderDeliveryClaim
			if err := ctx.db.First(&owner, claim.id).Error; err != nil || owner.HeartbeatAt.Year() <= 2000 || owner.UnresponsiveSince != nil {
				t.Fatalf("live claim expired: %+v %v", owner, err)
			}
		}
		// A provider can still be working when storage goes down. Once the
		// writes recover, its heartbeat must preempt an ongoing takeover.
		outage.Store(true)
		time.Sleep(238 * time.Second)
		outage.Store(false)
		if err := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Where("id = ?", claim.id).
			UpdateColumn("heartbeat_at", time.Unix(0, 0)).Error; err != nil {
			t.Fatal(err)
		}
		if err := releaseAbandonedDeliveries(ctx.db); err != nil {
			t.Fatal(err)
		}
		outage.Store(true)
		time.Sleep(120 * time.Second)
		outage.Store(false)
		ageReminderObservation(t, ctx.db, id, 120)
		if err := releaseAbandonedDeliveries(ctx.db); err != nil {
			t.Fatal(err)
		}
		var owner models.ContactReminderDeliveryClaim
		if err := ctx.db.First(&owner, claim.id).Error; err != nil || owner.HeartbeatAt.Year() <= 2000 || owner.UnresponsiveSince != nil || owner.Receipt != nil {
			t.Fatalf("lost live sender during interrupted renewal: %+v %v", owner, err)
		}
	})
}

func TestReminderDeliveryClaimReplacement(t *testing.T) {
	ctx := setupImportantDateTest(t)
	id := decemberBirthdayReminder(t, ctx)
	row := onlyPendingReminder(t, ctx, id)
	old, err := claimReminderDelivery(ctx.db, &row)
	if err != nil || old == nil {
		t.Fatalf("initial claim: %v", err)
	}
	// The first instance can resume after a long suspension. Its deferred
	// release must not clear the claim acquired by the recovering instance.
	if err := ctx.db.Delete(&models.ContactReminderDeliveryClaim{}, old.id).Error; err != nil {
		old.release()
		t.Fatal(err)
	}
	current, err := claimReminderDelivery(ctx.db, &row)
	old.release()
	if err != nil || current == nil {
		t.Fatalf("replacement claim: %v", err)
	}
	defer current.release()
	var owner models.ContactReminderDeliveryClaim
	if err := ctx.db.First(&owner, current.id).Error; err != nil || owner.ContactReminderID != id || owner.UserNotificationChannelID != row.UserNotificationChannelID {
		t.Fatalf("late release removed replacement claim: %+v %v", owner, err)
	}
}

// A database can fail again even during the final check. An interrupted
// observation must retain the claim, without blocking the next healthy scan.
func TestReminderDeliveryClaimInterruptedProbe(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		id := decemberBirthdayReminder(t, ctx)
		ch := reminderChannelForTest(t, ctx)
		owner := models.ContactReminderDeliveryClaim{
			ContactReminderID: id, UserNotificationChannelID: ch.ID,
			HeartbeatAt: time.Unix(0, 0), UnresponsiveSince: new(time.Unix(120, 0)),
		}
		if err := ctx.db.Create(&owner).Error; err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		outage := interruptReminderConfirmation(t, ctx)
		time.AfterFunc(time.Second, func() { outage.Store(true) })
		err := releaseAbandonedDeliveries(ctx.db)
		if err == nil || !outage.Load() {
			t.Fatalf("missing write interruption: %v", err)
		}
		assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "id", owner.ID, 1)
		outage.Store(false)
		mail := &mockMailer{}
		NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
		checkBirthdayRecovery(t, ctx, id, ch, mail, time.Now())
	})
}

func TestReminderDeliveryContentAtClaim(t *testing.T) {
	for _, edit := range []string{"rename_date", "rename_reminder", "reschedule", "rename_before_dispatch", "rename_during_send"} {
		t.Run(edit, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				id := decemberBirthdayReminder(t, ctx)
				var linked models.ContactReminder
				if err := ctx.db.First(&linked, id).Error; err != nil || linked.ImportantDateID == nil {
					t.Fatalf("missing birthday link: %v", err)
				}
				time.Sleep(time.Hour)
				edited := false
				change := func() {
					edited = true
					if edit == "rename_reminder" {
						_, err := NewReminderService(ctx.db).Update(id, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
							Label: "Revised", Type: linked.Type, Year: linked.Year, Month: linked.Month, Day: linked.Day,
						})
						if err != nil {
							t.Fatal(err)
						}
					} else {
						day := 19
						if edit == "reschedule" {
							day++
						}
						_, err := ctx.svc.Update(*linked.ImportantDateID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
							Label: "Revised", DatePrecision: "full", Year: new(1990), Month: new(12), Day: &day,
						})
						if err != nil {
							t.Fatal(err)
						}
					}
					var stored models.ContactReminder
					if err := ctx.db.First(&stored, id).Error; err != nil || stored.Label != "Revised" {
						t.Fatalf("edit not committed: %s, %v", stored.Label, err)
					}
					var claims int64
					want := int64(0)
					if edit == "rename_during_send" || edit == "rename_before_dispatch" {
						want = 1
					}
					if err := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Count(&claims).Error; err != nil || claims != want {
						t.Fatalf("claims at edit=%d, want %d: %v", claims, want, err)
					}
				}
				mail := &mockMailer{}
				var sender Mailer = mail
				if edit == "rename_during_send" {
					duringSend := &preferenceChangeMailer{change: change}
					sender, mail = duringSend, &duringSend.mockMailer
				} else if edit == "rename_before_dispatch" {
					if err := ctx.db.Callback().Update().Before("gorm:begin_transaction").Register("birthday:edit_before_dispatch", func(tx *gorm.DB) {
						columns, _ := tx.Statement.Dest.(map[string]any)
						if _, starting := columns["due_since"]; starting && !edited {
							change()
						}
					}); err != nil {
						t.Fatal(err)
					}
				} else if err := ctx.db.Callback().Create().Before("gorm:begin_transaction").Register("birthday:edit_before_claim", func(tx *gorm.DB) {
					if tx.Statement.Table == "contact_reminder_delivery_claims" && !edited {
						change()
					}
				}); err != nil {
					t.Fatal(err)
				}

				scheduler := NewReminderSchedulerService(ctx.db, sender, nil)
				scheduler.ProcessDueReminders()
				want, next, label := 1, "2027-12-19", "Revised"
				if edit == "reschedule" {
					want, next = 0, "2026-12-20"
				}
				if edit == "rename_during_send" {
					label = "Birthday"
				}
				firstScan := want
				if edit == "rename_before_dispatch" {
					firstScan = 0 // The next scan rebuilds the message from the new label.
				}
				if !edited || len(mail.calls) != firstScan {
					t.Fatalf("first scan: edited=%t, calls=%d, want %d", edited, len(mail.calls), firstScan)
				}
				scheduler.ProcessDueReminders()
				var history []models.UserNotificationSent
				if err := ctx.db.Find(&history).Error; err != nil || len(history) != want || len(mail.calls) != want {
					t.Fatalf("calls=%d history=%d, want %d: %v", len(mail.calls), len(history), want, err)
				}
				if want == 1 {
					sent, entry := mail.calls[0], history[0]
					if !strings.Contains(sent.Subject, label) || !strings.Contains(sent.Body, label) ||
						entry.SubjectLine != sent.Subject || ptrToStr(entry.Payload) != sent.Body || entry.Error != nil {
						t.Fatalf("expected %s in delivery and history: %+v, %+v", label, sent, entry)
					}
				}
				pending := onlyPendingReminder(t, ctx, id)
				if ptrToStr(pending.StartDate) != next || pending.ScheduledAt.UTC().Format("2006-01-02 15:04") != next+" 09:00" {
					t.Fatalf("wrong successor: %+v", pending)
				}
				time.Sleep(pending.ScheduledAt.Sub(time.Now()))
				scheduler.ProcessDueReminders()
				if len(mail.calls) != want+1 || !strings.Contains(mail.calls[want].Subject, "Revised") || !strings.Contains(mail.calls[want].Body, next) {
					t.Fatalf("wrong next delivery: %+v", mail.calls)
				}
			})
		})
	}
}

func TestReminderDeliveryContactChanges(t *testing.T) {
	for _, mode := range []string{
		"rename_before_claim", "rename_before_dispatch", "rename_during_send",
		"merge_before_claim", "merge_before_dispatch", "merge_during_send",
		"template_before_dispatch",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				id := decemberBirthdayReminder(t, ctx)
				svc := NewContactService(ctx.db)
				target := ctx.contactID
				var req dto.MergeContactsRequest
				if strings.HasPrefix(mode, "merge") {
					c, err := svc.CreateContact(ctx.vaultID, ctx.userID, dto.CreateContactRequest{FirstName: "Revised"})
					if err != nil {
						t.Fatal(err)
					}
					target = c.ID
					req = reviewedContactMerge(t, svc, ctx.vaultID, ctx.userID, target, ctx.contactID)
					for k := range req.FieldChoices {
						req.FieldChoices[k] = target
					}
				}
				time.Sleep(time.Hour)
				mail := &mockMailer{}
				edited := false
				change := func() {
					edited = true
					if mode == "template_before_dispatch" {
						if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("name_order", "Revised %first_name%").Error; err != nil {
							t.Fatal(err)
						}
					} else if target == ctx.contactID {
						if _, err := svc.UpdateContact(ctx.contactID, ctx.vaultID, ctx.userID, dto.UpdateContactRequest{FirstName: "Revised"}); err != nil {
							t.Fatal(err)
						}
					} else if _, err := svc.MergeContacts(ctx.vaultID, ctx.userID, req); err != nil {
						t.Fatal(err)
					}
					var rem models.ContactReminder
					if err := ctx.db.Preload("Contact").First(&rem, id).Error; err != nil || rem.ContactID != target || (mode != "template_before_dispatch" && ptrToStr(rem.Contact.FirstName) != "Revised") || rem.ImportantDateID == nil {
						t.Fatalf("incomplete edit %v %s", err, ptrToStr(rem.Contact.FirstName))
					}
					var claims int64
					if err := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Count(&claims).Error; err != nil {
						t.Fatal(err)
					}
					wantClaims := int64(1)
					if strings.HasSuffix(mode, "claim") {
						wantClaims = 0
					}
					if claims != wantClaims || len(mail.calls) != 0 {
						t.Fatalf("expected change with %d claims before mail sent, got %d claims and %d calls", wantClaims, claims, len(mail.calls))
					}
				}
				var sender Mailer = mail
				duringSend := strings.HasSuffix(mode, "during_send")
				if duringSend {
					provider := &preferenceChangeMailer{change: change}
					sender, mail = provider, &provider.mockMailer
				} else if strings.HasSuffix(mode, "claim") {
					if err := ctx.db.Callback().Create().Before("gorm:begin_transaction").Register("calendar:contact_before_claim", func(tx *gorm.DB) {
						if tx.Statement.Table == "contact_reminder_delivery_claims" && !edited {
							change()
						}
					}); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := ctx.db.Callback().Update().Before("gorm:begin_transaction").Register("calendar:contact_before_dispatch", func(tx *gorm.DB) {
						m, _ := tx.Statement.Dest.(map[string]any)
						if _, ok := m["due_since"]; ok && !edited {
							change()
						}
					}); err != nil {
						t.Fatal(err)
					}
				}
				s := NewReminderSchedulerService(ctx.db, sender, nil)
				s.ProcessDueReminders()
				wantFirst := 1
				if strings.HasSuffix(mode, "before_dispatch") {
					wantFirst = 0
				}
				if !edited || len(mail.calls) != wantFirst {
					t.Fatalf("edited=%t, first scan sent %d, want %d", edited, len(mail.calls), wantFirst)
				}
				s.ProcessDueReminders()
				var history []models.UserNotificationSent
				if err := ctx.db.Find(&history).Error; err != nil || len(history) != 1 || len(mail.calls) != 1 || !edited {
					t.Fatalf("history=%d sends=%d edit=%t err=%v", len(history), len(mail.calls), edited, err)
				}
				sent := mail.calls[0]
				next := onlyPendingReminder(t, ctx, id)
				name := "Revised"
				if duringSend {
					name = "John"
				}
				if !strings.Contains(sent.Subject, name) || !strings.Contains(sent.Body, name) || sent.Subject != history[0].SubjectLine || sent.Body != ptrToStr(history[0].Payload) || history[0].Error != nil || ptrToStr(next.StartDate) != "2027-12-19" {
					t.Fatalf("expected %q and one successor: %+v, %+v, %+v", name, sent, history, next)
				}
				time.Sleep(next.ScheduledAt.Sub(time.Now()))
				s.ProcessDueReminders()
				if len(mail.calls) != 2 || !strings.Contains(mail.calls[1].Subject, "Revised") || !strings.Contains(mail.calls[1].Body, "2027-12-19") {
					t.Fatalf("wrong successor: %+v", mail.calls)
				}
			})
		})
	}
}

// Before streak eligibility was recorded separately, a delivery ID on an
// error meant that the failure contributed to the channel's streak.
func TestAutoMigrateReminderFailureHistory(t *testing.T) {
	db := testutil.SetupTestDB(t)
	m := db.Migrator()
	ch := models.UserNotificationChannel{Content: "history@example.test", Type: "email", Fails: 1, Active: true}
	var history models.UserNotificationSent
	if err := db.Create(&ch).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []*uint{new(uint(42)), nil} {
		row := models.UserNotificationSent{
			UserNotificationChannelID: ch.ID, ReminderDeliveryID: id, SentAt: time.Now(),
			SubjectLine: "Visit", Error: new("rejected"),
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := m.DropColumn(&history, "ExcludedFromStreak"); err != nil {
		t.Fatal(err)
	}
	if m.HasColumn(&history, "ExcludedFromStreak") {
		t.Fatal("expected pre-upgrade notification schema")
	}
	for range 2 {
		if err := database.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		var rows []models.UserNotificationSent
		if err := db.Order("id").Find(&rows, "user_notification_channel_id = ?", ch.ID).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ReminderDeliveryID == nil || *rows[0].ReminderDeliveryID != 42 || rows[1].ReminderDeliveryID != nil {
			t.Fatalf("unexpected delivery identities after upgrade: %+v", rows)
		}
		var counted int64
		if err := reminderFailures(db, ch.ID).Count(&counted).Error; err != nil || counted != 1 {
			t.Fatalf("counted failures after upgrade: %d, error: %v", counted, err)
		}
		if !m.HasIndex(&history, "ReminderDeliveryID") {
			t.Fatal("missing delivery identity index")
		}
	}
}
