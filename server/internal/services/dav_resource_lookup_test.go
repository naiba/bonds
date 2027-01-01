package services

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// Exercise the candidate query issued by resolveDavObject. A timing threshold
// would miss a table scan on fast hardware and fail spuriously on a busy host.
func TestDavResourceLookupScale(t *testing.T) {
	svc, _, _, vault, _, _ := setupDavSyncTest(t)
	db := svc.db
	book := models.AddressBookSubscription{ID: "maple", URI: "https://dav.example.test/", VaultID: vault, AddressBookPath: "/people/"}
	const count = 20000
	states := make([]models.ContactSubscriptionState, count)
	for i := range states {
		id := fmt.Sprintf("person-%d", i)
		states[i] = models.ContactSubscriptionState{AddressBookSubscriptionID: book.ID, ContactID: id, DistantURI: "/people/" + id + ".vcf"}
	}
	states[0].DistantURI = "https://dav.example.test/p%65ople/%70erson-0.vcf"
	if err := db.CreateInBatches(&states, 200).Error; err != nil {
		t.Fatal(err)
	}
	var sql string
	var args []any
	if err := db.Callback().Query().After("gorm:query").Register("test:resource_plan", func(tx *gorm.DB) {
		if _, candidate := tx.Statement.Dest.(*[]string); sql == "" && candidate && strings.Contains(tx.Statement.SQL.String(), "distant_uri") {
			sql = tx.Statement.SQL.String()
			args = append(args, tx.Statement.Vars...)
		}
	}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	const probes = 40
	for i := range probes {
		j := i * 499
		q, err := matchingDavObject(davPublicationCandidates(db).Where("state.address_book_subscription_id = ?", book.ID), &book, fmt.Sprintf("/people/person-%d.vcf", j))
		if err != nil {
			t.Fatal(err)
		}
		var got []models.ContactSubscriptionState
		if err = q.Find(&got).Error; err != nil || len(got) != 1 || got[0].ID != states[j].ID {
			t.Fatalf("lookup %d returned %d matches: %v", j, len(got), err)
		}
	}
	t.Logf("%d mappings, %d lookups, mean %s", count, probes, time.Since(start)/probes)
	if db.Dialector.Name() == "sqlite" {
		var plan []struct{ Detail string }
		if sql == "" {
			t.Fatal("candidate query missing")
		}
		if err := db.Raw("EXPLAIN QUERY PLAN "+sql, args...).Scan(&plan).Error; err != nil {
			t.Fatal(err)
		}
		t.Logf("candidate access: %v", plan)
		indexed := false
		for _, row := range plan {
			if strings.Contains(row.Detail, "SEARCH") && strings.Count(row.Detail, "=?") >= 2 {
				indexed = true
			}
		}
		if !indexed {
			t.Error("candidate lookup scans unrelated mappings in this subscription")
		}
	}
	// A full pull also rules out a withdrawal on every card and checks
	// UID ownership when a new or renamed resource has no path match.
	var probesSQL []string
	var probeArgs [][]any
	if err := db.Callback().Query().After("gorm:query").Register("test:uid_plan", func(tx *gorm.DB) {
		if tx.DryRun {
			return
		}
		probesSQL = append(probesSQL, tx.Statement.SQL.String())
		probeArgs = append(probeArgs, append([]any{}, tx.Statement.Vars...))
	}); err != nil {
		t.Fatal(err)
	}
	card := makeVCard("Maple", "Lane", "new-person")
	if echo, err := retiringDavEcho(db, &book, carddav.AddressObject{Path: "/people/new.vcf", Card: card}); err != nil || echo {
		t.Fatalf("withdrawal lookup: %v %v", echo, err)
	}
	paths := davCollectionPaths{full: true}
	if match, err := paths.renamedObject(db, &book, "new-person"); err != nil || match.ContactID != "" {
		t.Fatalf("rename lookup: %s %v", match.ContactID, err)
	}
	if db.Dialector.Name() == "sqlite" {
		if len(probesSQL) < 3 {
			t.Fatal("missing UID lookup")
		}
		for i, q := range probesSQL {
			var plan []struct{ Detail string }
			if err := db.Raw("EXPLAIN QUERY PLAN "+q, probeArgs[i]...).Scan(&plan).Error; err != nil {
				t.Fatal(err)
			}
			t.Logf("UID access: %v", plan)
			for _, row := range plan {
				if strings.HasSuffix(row.Detail, "(address_book_subscription_id=?)") || strings.HasSuffix(row.Detail, "(vault_id=?)") || strings.HasPrefix(row.Detail, "SCAN state") || strings.HasPrefix(row.Detail, "SCAN contact") {
					t.Errorf("UID lookup scans unrelated mappings: %s", row.Detail)
				}
			}
		}
	}
	for i := range 2 {
		if err := db.Create(&models.Contact{ID: states[i].ContactID, VaultID: vault}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Equal indexed prefixes must not merge distinct external identities.
	prefix := strings.Repeat("a", 128)
	for i := range 2 {
		uid := fmt.Sprintf("%s%d", prefix, i)
		if err := db.Model(&states[i]).UpdateColumn("assigned_uid", uid).Error; err != nil {
			t.Fatal(err)
		}
	}
	// A missing listing cannot prove that a resource moved. A complete
	// REPORT with only the new href establishes that both old paths went away.
	if match, err := paths.renamedObject(db, &book, prefix+"0"); err != nil || match.ContactID != "" {
		t.Fatalf("rename without a listing: %s %v", match.ContactID, err)
	}
	paths.paths = map[string]bool{"/people/new.vcf": true}
	paths.updated = paths.paths
	for i := range 2 {
		match, err := paths.renamedObject(db, &book, fmt.Sprintf("%s%d", prefix, i))
		if err != nil || match.ID != states[i].ID {
			t.Fatalf("UID prefix selected %d for %d: %v", match.ID, i, err)
		}
	}
	// A different collection can have the same filename.
	other := models.ContactSubscriptionState{AddressBookSubscriptionID: book.ID, ContactID: "other", DistantURI: "/other/person-0.vcf"}
	if err := db.Create(&models.Contact{ID: other.ContactID, VaultID: vault}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	if match, err := resolveDavObject(db, &book, "/people/person-0.vcf"); err != nil || match.ID != states[0].ID {
		t.Fatalf("filename matched a different collection: %d %v", match.ID, err)
	}
	alias := models.ContactSubscriptionState{AddressBookSubscriptionID: book.ID, ContactID: "alias", DistantURI: "/people/person-0.vcf"}
	if err := db.Create(&models.Contact{ID: alias.ContactID, VaultID: vault}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&alias).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := resolveDavObject(db, &book, alias.DistantURI); !errors.Is(err, errDavObjectChanged) {
		t.Fatalf("ambiguous owner accepted: %v", err)
	}
}

// Simulate an upgrade interrupted on the second page. Unindexed paths must
// still be discoverable, and a subsequent move must not inherit a stale key.
func TestDavResourceLookupUpgrade(t *testing.T) {
	svc, _, _, vault, _, _ := setupDavSyncTest(t)
	db := svc.db
	book := models.AddressBookSubscription{ID: "legacy", VaultID: vault, URI: "https://dav.example.test/", AddressBookPath: "/people/"}
	states := make([]models.ContactSubscriptionState, 202)
	for i := range states {
		states[i] = models.ContactSubscriptionState{ContactID: fmt.Sprintf("owner-%d", i), AddressBookSubscriptionID: book.ID, DistantURI: fmt.Sprintf("/people/person-%d.vcf", i), DistantEtag: "accepted"}
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.CreateInBatches(&states, 100).Error)
	last := states[len(states)-1]
	check(db.First(&last, last.ID).Error)
	owner := models.Contact{ID: last.ContactID, VaultID: vault, DistantURI: &last.DistantURI}
	check(db.Create(&owner).Error)
	for _, table := range []string{"contacts", "contact_subscription_states"} {
		check(db.Table(table).Where("distant_uri IS NOT NULL").UpdateColumn("dav_filename_key", 0).Error)
	}
	var attempts int
	denied := errors.New("index write unavailable")
	check(db.Callback().Update().Before("gorm:update").Register("test:filename_backfill", func(tx *gorm.DB) {
		if tx.Statement.Table == "contact_subscription_states" {
			attempts++
			if attempts == 202 {
				tx.AddError(denied)
			}
		}
	}))
	if err := database.AutoMigrate(db); !errors.Is(err, denied) {
		t.Fatalf("expected interrupted backfill, got %v (%d writes)", err, attempts)
	}
	check(db.Callback().Update().Remove("test:filename_backfill"))
	var count int64
	check(db.Model(&models.ContactSubscriptionState{}).Where("dav_filename_key = 0").Count(&count).Error)
	if count != 2 {
		t.Fatalf("interrupted page left %d rows", count)
	}
	current, err := resolveDavObject(db, &book, "https://dav.example.test/people/%70erson-201.vcf")
	check(err)
	if current.ID != last.ID || current.DistantEtag != "accepted" || !current.UpdatedAt.Equal(last.UpdatedAt) {
		t.Fatalf("unindexed owner changed: %+v", current)
	}
	const moved = "/people/new.vcf"
	check(db.Transaction(func(tx *gorm.DB) error { return moveDavMapping(tx, &book, &current, moved) }))
	for range 2 {
		check(database.AutoMigrate(db))
	}
	check(db.Model(&models.ContactSubscriptionState{}).Where("dav_filename_key = 0").Count(&count).Error)
	if count != 0 {
		t.Fatalf("unfinished mappings: %d", count)
	}
	check(db.First(&owner, "id = ?", last.ContactID).Error)
	if owner.DistantURI == nil || *owner.DistantURI != moved || owner.DavFilenameKey != models.DavFilenameKey(moved) {
		t.Fatal("legacy owner did not move with mapping")
	}
	old, err := resolveDavObject(db, &book, last.DistantURI)
	check(err)
	current, err = resolveDavObject(db, &book, "https://dav.example.test/people/%6Eew.vcf")
	check(err)
	if old.ContactID != "" || current.ID != last.ID || current.DistantEtag != "" || current.DavFilenameKey != models.DavFilenameKey(moved) {
		t.Fatal("stale mapping after recovery")
	}
}
