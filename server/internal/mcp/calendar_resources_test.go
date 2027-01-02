package mcp

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

func TestCalendarResourcesHideLegacyProjectionYear(t *testing.T) {
	ctx := setupMCPNameOrderTest(t)
	d := models.ContactImportantDate{ContactID: ctx.contact.ID, Label: "Birthday", CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15), Year: new(2000), Month: new(9), Day: new(12), DatePrecision: "full"}
	if err := ctx.db.Create(&d).Error; err != nil {
		t.Fatal(err)
	}
	r := models.ContactReminder{ContactID: ctx.contact.ID, Label: d.Label, Type: "recurring_year", CalendarType: d.CalendarType, OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay, Year: d.Year, Month: d.Month, Day: d.Day}
	if err := ctx.db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	fetcher := NewResourceFetcher(ctx.db, services.NewVaultService(ctx.db))
	fetch := func(kind string, id any) any {
		t.Helper()
		result, err := fetcher.Fetch(ctx.userID, FetchResourceArgs{URI: fmt.Sprintf("bonds://%s/%v", kind, id)})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	contact := fetch("contact", ctx.contact.ID).(models.Contact)
	if len(contact.ImportantDates) != 1 {
		t.Fatalf("got %d dates", len(contact.ImportantDates))
	}
	for _, got := range []models.ContactImportantDate{contact.ImportantDates[0], fetch("important-date", d.ID).(models.ContactImportantDate)} {
		if got.Year != nil || got.DatePrecision != "month_day" || !got.IsYearUnknown || got.OriginalMonth == nil || *got.OriginalMonth != 8 {
			t.Errorf("date %d exposed reference year or lost precision", got.ID)
		}
	}
	if got := fetch("reminder", r.ID).(models.ContactReminder); got.Year != nil || got.OriginalDay == nil || *got.OriginalDay != 15 {
		t.Error("reminder exposed reference year or lost original day")
	}
	var stored models.ContactImportantDate
	if err := ctx.db.First(&stored, d.ID).Error; err != nil || stored.Year == nil || *stored.Year != 2000 {
		t.Errorf("read mutated stored date: %v", err)
	}
}

func TestCalendarStructuredSearchUsesLocalOccurrences(t *testing.T) {
	ctx := setupMCPNameOrderTest(t)
	now := time.Now().UTC()
	zone := "Pacific/Kiritimati"
	if now.Hour() < 10 {
		zone = "Pacific/Pago_Pago"
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	if err = ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", zone).Error; err != nil {
		t.Fatal(err)
	}
	today := now.In(loc)
	for label, day := range map[string]time.Time{"Weekly": today.AddDate(0, 0, -7), "Old": today.AddDate(-1, 0, 0), "Server day": now} {
		kind := "one_time"
		if label == "Weekly" {
			kind = "recurring_week"
		}
		r := models.ContactReminder{ContactID: ctx.contact.ID, Label: label, Type: kind, Year: new(day.Year()), Month: new(int(day.Month())), Day: new(day.Day())}
		if err = ctx.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	next := time.Date(today.Year(), today.Month()+1, 1, 0, 0, 0, 0, loc)
	conv, _ := calendar.Get(calendar.Lunar)
	original, err := conv.FromGregorian(calendar.GregorianDate{Year: next.Year(), Month: int(next.Month()), Day: 1})
	if err != nil {
		t.Fatal(err)
	}
	birthday := models.ContactImportantDate{ContactID: ctx.contact.ID, Label: "Birthday", CalendarType: "lunar", OriginalMonth: &original.Month, OriginalDay: &original.Day, Month: new(int(today.Month())), Day: new(1), DatePrecision: "month_day"}
	if err = ctx.db.Create(&birthday).Error; err != nil {
		t.Fatal(err)
	}
	searcher := NewBondsSearcher(ctx.db, nil, services.NewVaultService(ctx.db))
	for query, want := range map[string]string{"今天的提醒": "Weekly", "下个月生日": "Birthday"} {
		result, err := searcher.Search(ctx.userID, SearchBondsArgs{VaultID: ctx.vaultID, Query: query})
		if err != nil || len(result.Results) != 1 || result.Results[0].Title != want {
			t.Errorf("%s: want only %s, got %+v %v", query, want, result, err)
		}
	}
}

func TestCalendarSearchBeyondParameterLimit(t *testing.T) {
	ctx := setupMCPNameOrderTest(t)
	searcher := NewBondsSearcher(ctx.db, nil, services.NewVaultService(ctx.db))
	size := 32768
	if ctx.db.Dialector.Name() == "postgres" {
		size = 65536
	}
	today, err := searcher.localToday(ctx.userID)
	if err != nil {
		t.Fatal(err)
	}
	next := time.Date(today.Year(), today.Month()+1, 1, 0, 0, 0, 0, today.Location())
	for _, tc := range []struct {
		query, title, insert string
		date                 time.Time
	}{
		{"今天的提醒", "Visit", `INSERT INTO contact_reminders(contact_id,label,type,year,month,day)
            SELECT ?, 'Visit','one_time',?,?,? FROM dates`, today},
		{"下个月生日", "Birthday", `INSERT INTO contact_important_dates(contact_id,label,date_precision,year,month,day)
            SELECT ?,CASE WHEN n <= 800 THEN 'Anniversary' ELSE 'Birthday' END,'full',?,?,? FROM dates`, next},
	} {
		t.Run(tc.query, func(t *testing.T) {
			const series = "WITH RECURSIVE dates(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM dates WHERE n<?) "
			if err := ctx.db.Exec(series+tc.insert, size, ctx.contact.ID, tc.date.Year(), int(tc.date.Month()), tc.date.Day()).Error; err != nil {
				t.Fatal(err)
			}
			got, err := searcher.Search(ctx.userID, SearchBondsArgs{VaultID: ctx.vaultID, Query: tc.query, PerPage: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Results) != 1 || got.Results[0].Title != tc.title {
				t.Fatalf("search %q: %+v", tc.query, got.Results)
			}
		})
	}
}

func TestReminderResourceUsesLunarSourceAfterBirthdayEdit(t *testing.T) {
	ctx := setupMCPNameOrderTest(t)
	r := models.ContactReminder{
		ContactID: ctx.contact.ID, Label: "Visit", Type: "recurring_month",
		CalendarType: "lunar", OriginalYear: new(2025), OriginalMonth: new(1), OriginalDay: new(15),
		Year: new(1990), Month: new(5), Day: new(15),
	}
	if err := ctx.db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	fetcher := NewResourceFetcher(ctx.db, services.NewVaultService(ctx.db))
	result, err := fetcher.Fetch(ctx.userID, FetchResourceArgs{URI: fmt.Sprintf("bonds://reminder/%d", r.ID)})
	if err != nil {
		t.Fatal(err)
	}
	got := result.(models.ContactReminder)
	if got.Year == nil || *got.Year != 2025 || got.Month == nil || *got.Month != 2 || got.Day == nil || *got.Day != 12 {
		t.Error("exposed the linked birthday instead of the reminder's Gregorian date")
	}
}

func TestFirstMeetingInCalendarResources(t *testing.T) {
	ctx := setupMCPNameOrderTest(t)
	at := time.Date(9999, 12, 31, 18, 0, 0, 123456000, time.FixedZone("", -8*3600))
	if err := ctx.db.Model(&models.Contact{}).Where("id = ?", ctx.contact.ID).UpdateColumn("first_met_at", at).Error; err != nil {
		t.Fatal(err)
	}
	d := models.ContactImportantDate{ContactID: ctx.contact.ID, Label: "Birthday", Month: new(4), Day: new(11)}
	n := models.Note{ContactID: ctx.contact.ID, VaultID: ctx.vaultID, Body: "Garden"}
	r := models.ContactReminder{ContactID: ctx.contact.ID, Label: "Garden", Type: "recurring_year", Month: d.Month, Day: d.Day}
	for _, item := range []any{&d, &n, &r} {
		if err := ctx.db.Create(item).Error; err != nil {
			t.Fatal(err)
		}
	}
	f := NewResourceFetcher(ctx.db, services.NewVaultService(ctx.db))
	for kind, id := range map[string]any{"contact": ctx.contact.ID, "important-date": d.ID, "note": n.ID, "reminder": r.ID} {
		res, err := f.Fetch(ctx.userID, FetchResourceArgs{URI: fmt.Sprintf("bonds://%s/%v", kind, id)})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(res)
		if err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		var got struct {
			FirstMetAt *time.Time     `json:"first_met_at"`
			Contact    models.Contact `json:"contact"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if kind != "contact" {
			got.FirstMetAt = got.Contact.FirstMetAt
		}
		if got.FirstMetAt == nil || !got.FirstMetAt.Equal(at) {
			t.Errorf("%s: wrong instant %v", kind, got.FirstMetAt)
		}
	}
}

func TestFirstMeetingMeaningAfterMergeInMCP(t *testing.T) {
	ctx := setupMCPNameOrderTest(t)
	svc := services.NewContactService(ctx.db)
	fetcher := NewResourceFetcher(ctx.db, services.NewVaultService(ctx.db))
	day := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	for _, instant := range []bool{false, true} {
		create := func(real bool) string {
			at := day
			if real {
				at = day.In(time.FixedZone("", 8*3600))
			}
			c, e := svc.CreateContact(ctx.vaultID, ctx.userID, dto.CreateContactRequest{FirstName: "Birch", FirstMetAt: &at})
			check(e)
			return c.ID
		}
		target, source := create(!instant), create(instant)
		req := dto.MergeContactsRequest{TargetContactID: target, SourceContactIDs: []string{source}, FieldChoices: map[string]string{"first_met": source}}
		preview, e := svc.PreviewContactMerge(ctx.vaultID, ctx.userID, req)
		check(e)
		req.ReviewToken = preview.ReviewToken
		_, e = svc.MergeContacts(ctx.vaultID, ctx.userID, req)
		check(e)
		_, e = svc.UpdateContact(target, ctx.vaultID, ctx.userID, dto.UpdateContactRequest{ChangedFields: &[]string{"first_name"}, FirstName: "Orchard"})
		check(e)
		note := models.Note{VaultID: ctx.vaultID, ContactID: target, Body: "Garden"}
		check(ctx.db.Create(&note).Error)
		res, e := fetcher.Fetch(ctx.userID, FetchResourceArgs{URI: fmt.Sprintf("bonds://note/%d", note.ID)})
		check(e)
		got := res.(models.Note).Contact
		if got.FirstMetIsInstant == nil || *got.FirstMetIsInstant != instant || got.FirstMetAt == nil || !got.FirstMetAt.Equal(day) {
			t.Fatalf("wrong meeting in note %+v", got)
		}
	}
}
