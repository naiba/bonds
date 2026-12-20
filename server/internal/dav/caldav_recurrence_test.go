package dav

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/services"
)

func TestCalDAVImportantDateETagTracksCalendarContent(t *testing.T) {
	for _, kind := range []string{"lunar", "gregorian", "month_day"} {
		t.Run(kind, func(t *testing.T) {
			backend, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Calendar", "Reader")
			path := "/dav/calendars/" + user + "/" + vault + "/"
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC).Sub(time.Now()))
				req := dto.CreateImportantDateRequest{Label: "Birthday", Year: new(1990), Month: new(8), Day: new(15)}
				switch kind {
				case "lunar":
					req = dto.CreateImportantDateRequest{Label: "Mid-Autumn", CalendarType: "lunar", OriginalYear: new(1990), OriginalMonth: new(8), OriginalDay: new(15)}
				case "month_day":
					req.Year = nil
					req.DatePrecision = "month_day"
				}
				if _, err := services.NewImportantDateService(db).Create(c.ID, vault, req); err != nil {
					t.Fatal(err)
				}
				read := func() (string, string) {
					t.Helper()
					list, err := backend.ListCalendarObjects(ctx, path, nil)
					if err != nil || len(list) != 1 {
						t.Fatalf("list: %v %v", list, err)
					}
					stamp := list[0].Data.Children[0].Props.Get(ical.PropDateTimeStamp)
					if stamp == nil || !strings.HasSuffix(stamp.Value, "Z") {
						t.Fatalf("expected UTC DTSTAMP, got %v", stamp)
					}
					obj, err := backend.GetCalendarObject(ctx, list[0].Path, nil)
					if err != nil || obj.ETag == "" || obj.ETag != list[0].ETag {
						t.Fatalf("GET disagrees with list: %v %v", obj, err)
					}
					props := obj.Data.Children[0].Props
					if kind == "lunar" {
						return obj.ETag, props.Get(ical.PropRecurrenceDates).Value
					}
					return obj.ETag, props.Get(ical.PropDateTimeStart).Value
				}
				tag, dates := read()
				if again, same := read(); again != tag || same != dates {
					t.Fatal("unstable export")
				}
				time.Sleep(time.Hour)
				after, next := read()
				if kind == "gregorian" {
					if dates != next || after != tag {
						t.Error("fixed Gregorian event changed during rollover")
					}
				} else if dates == next || after == tag {
					t.Errorf("rolling %s %s -> %s, ETag %q -> %q", kind, dates, next, tag, after)
				}
				if kind == "lunar" {
					checkLunarAnniversaries(t, dates, 8, 15, 2016, 2035)
					checkLunarAnniversaries(t, next, 8, 15, 2017, 2036)
				}
				list, err := backend.QueryCalendarObjects(ctx, path, nil)
				if err != nil || len(list) != 1 || list[0].ETag != after {
					t.Fatalf("query %v %v", list, err)
				}
				put, err := backend.PutCalendarObject(ctx, list[0].Path, list[0].Data, nil)
				if err != nil {
					t.Fatal(err)
				}
				if got, _ := read(); got != put.ETag {
					t.Errorf("PUT ETag %q, GET %q", put.ETag, got)
				}
			})
		})
	}
}
