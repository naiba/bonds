package services

import (
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestSearchCandidateReads(t *testing.T) {
	move, owner, vault, other, user := setupContactMoveTest(t)
	db := move.db
	engine := openSearchIndex(t, t.TempDir()+"/candidates")
	defer engine.Close()
	index := NewSearchServiceWithDB(db, engine)
	notes := make([]models.Note, 21)
	for i := range notes {
		notes[i] = models.Note{VaultID: vault, ContactID: owner, Body: "Hazel"}
	}
	checkDavPublication(t, db.CreateInBatches(notes, 40).Error)
	for _, n := range notes {
		checkDavPublication(t, index.IndexNote(&n))
	}
	rows := int64(0)
	var sampledHeap uint64
	fail := false
	checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("search:candidates", func(tx *gorm.DB) {
		if tx.Statement.Table == "contacts" || tx.Statement.Table == "notes" {
			rows += tx.RowsAffected
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			sampledHeap = max(sampledHeap, mem.HeapAlloc)
			if fail && tx.Statement.Table == "notes" {
				fail = false
				tx.AddError(errors.New("visibility interrupted"))
			}
		}
	}))
	for _, unrelated := range []int{0, 2000} {
		if unrelated > 0 {
			contacts := make([]models.Contact, unrelated)
			extra := make([]models.Note, unrelated)
			for i := range extra {
				contacts[i] = models.Contact{FirstName: new("Birch"), VaultID: vault, Listed: true}
				extra[i] = models.Note{ContactID: owner, VaultID: vault, Body: "Oak"}
			}
			checkDavPublication(t, db.CreateInBatches(contacts, 20).Error)
			checkDavPublication(t, db.CreateInBatches(extra, 40).Error)
		}
		seen := map[string]bool{}
		for page := 1; page <= 3; page++ {
			rows = 0
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			sampledHeap = before.HeapAlloc
			start := time.Now()
			r, err := index.SearchForUser(vault, user, "Haz", page, 0)
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			checkDavPublication(t, err)
			t.Logf("unrelated=%d hits=%d page=%d returned=%d dbCandidateRows=%d allocated=%d sampledHeapGrowth=%d duration=%v", 2*unrelated, r.Total, page, len(r.Notes), rows, after.TotalAlloc-before.TotalAlloc, max(sampledHeap, after.HeapAlloc)-before.HeapAlloc, elapsed)
			if rows > 42 {
				t.Errorf("read %d contact/note rows for only 21 matches", rows)
			}
			if r.Total != 21 || len(r.Contacts) != 0 || len(r.Notes) != []int{20, 1, 0}[page-1] {
				t.Fatalf("incorrect page %+v", r)
			}
			for _, hit := range r.Notes {
				if seen[hit.ID] || hit.ContactID != owner {
					t.Fatalf("invalid result %+v", hit)
				}
				seen[hit.ID] = true
			}
		}
		if len(seen) != len(notes) {
			t.Fatal("missing results")
		}
	}
	// Hidden hits cross several candidate batches. Neither a stale index
	// nor a failed visibility read may publish partial results.
	for i := range 230 {
		checkDavPublication(t, engine.IndexNote(fmt.Sprint(100000+i), vault, owner, "", "Hazel"))
	}
	fail = true
	r, err := index.SearchForUser(vault, user, "Haz", 1, 20)
	if err == nil || r != nil || fail {
		t.Fatalf("published failed visibility read %+v err=%v", r, err)
	}
	r, err = index.SearchForUser(vault, user, "Haz", 2, 20)
	checkDavPublication(t, err)
	if r.Total != 21 || len(r.Notes) != 1 {
		t.Fatalf("invalid retry %+v", r)
	}
	checkSearchCount(t, index, other, user, "Haz", 0)
	t.Logf("after failure: 230 stale hits, total=%d page2=%d other=0", r.Total, len(r.Notes))
}
