package dav

import (
	"encoding/xml"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/search"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
)

func TestDeviceBirthdayNameComponents(t *testing.T) {
	app, db := setupDAVHTTPTestWithDB(t)
	user, email, password := createDAVHTTPTestUser(t, db)
	vault, _ := createDAVHTTPTestContact(t, db, user, "Oak", "Branch")
	root := "/dav/addressbooks/" + user + "/" + vault + "/"
	path := root + "new.vcf"
	id, tag := "", ""
	write := func(line, formatted, day string) {
		t.Helper()
		body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:" + formatted + "\r\n"
		if id != "" {
			body += "UID:" + id + "\r\n"
		}
		if line != "" {
			body += "N:" + line + "\r\n"
		}
		body += "BDAY:199204" + day + "\r\nEND:VCARD\r\n"
		req := httptest.NewRequest("PUT", path, strings.NewReader(body))
		req.SetBasicAuth(email, password)
		req.Header.Set("Content-Type", "text/vcard")
		if tag != "" {
			req.Header.Set("If-Match", tag)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != 201 {
			t.Fatal("device PUT", rec.Code)
		}
		if id == "" {
			path = rec.Header().Get("Location")
		}
	}
	read := func(expected, day string, formatted ...string) {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth(email, password)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		raw := rec.Body.String()
		card, err := vcard.NewDecoder(rec.Body).Decode()
		if rec.Code != 200 || err != nil || card.Value("UID") == "" || id != "" && card.Value("UID") != id || rec.Header().Get("ETag") == "" {
			t.Fatal("device GET", rec.Code, err)
		}
		id, tag = card.Value("UID"), rec.Header().Get("ETag")
		if len(formatted) > 0 && card.Value("FN") != formatted[0] {
			t.Errorf("expected FN %q, got %q", formatted[0], card.Value("FN"))
		}
		t.Logf("%s expected N=%q day=%s response=%q", db.Dialector.Name(), expected, day, raw)
		if !strings.Contains(raw, "\r\nN:"+expected+"\r\n") || strings.ReplaceAll(card.Value("BDAY"), "-", "") != "199204"+day {
			t.Error("incorrect name or birthday")
		}
	}
	const original = `Grove\;West;June;Rose;Dr;II`
	write(";;Rose;Dr;II", "Dr Rose II", "07")
	read(";;Rose;Dr;II", "07", "Dr Rose II")
	write("", "Dr Rose II", "08")
	read(";;Rose;Dr;II", "08", "Dr Rose II")
	write(";;Rose", "Dr Rose Rose II", "09")
	read(";Rose;Rose;Dr;II", "09", "Dr Rose Rose II")
	write(";;Rose;Dr;II", "Dr Rose II", "10")
	read(";;Rose;Dr;II", "10", "Dr Rose II")
	write("", "Dr June Rose Grove II", "10")
	read("Grove;June;Rose;Dr;II", "10", "Dr June Rose Grove II")
	write(original, "June", "11")
	read(original, "11")
	svc := services.NewContactService(db)
	old, err := svc.PrepareContactEdit(id, vault, user, dto.PrepareProfileSubmissionRequest{Kind: "profile"})
	if err != nil {
		t.Fatal(err)
	}
	// Changing only the optional components must fence a delayed name edit.
	const changed = `Grove\;West;June;;Prof;III`
	write(changed, "June", "11")
	read(changed, "11")
	_, err = svc.UpdateContact(id, vault, user, dto.UpdateContactRequest{FirstName: "Stale", ChangedFields: &[]string{"first_name"}, SubmissionID: old.SubmissionID})
	if err != services.ErrProfileSubmissionConflict {
		t.Error("late edit overwrote a device change", err)
	}
	read(changed, "11")
	// An FN-only device did not supply any optional name components.
	write("", "June", "12")
	read(";June;;Prof;III", "12")
	write("Grove;June", "June", "13")
	read("Grove;June;;Prof;III", "13")
	write("Grove;June;;;", "June", "14")
	read("Grove;June;;;", "14")
	write(";;Mary;Rev;IV", "June", "15")
	read(";June;Mary;Rev;IV", "15", "Rev June Mary IV")
	write(";;;;", "Willow\\NTree", "16")
	read(";Willow\\nTree;;;", "16", "Willow\nTree")
	write(";;;;", "Willow\\\\NTree", "17")
	read(";Willow\\\\NTree;;;", "17", "Willow\\NTree")
}

func TestDeviceComponentLists(t *testing.T) {
	app, db := setupDAVHTTPTestWithDB(t)
	user, email, password := createDAVHTTPTestUser(t, db)
	vault, _ := createDAVHTTPTestContact(t, db, user, "Oak", "Branch")
	book := "/dav/addressbooks/" + user + "/" + vault + "/"
	path := book + "new.vcf"
	request := func(method, body, tag string) *httptest.ResponseRecorder {
		target := path
		if method == "REPORT" {
			target = book
		}
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.SetBasicAuth(email, password)
		req.Header.Set("Content-Type", "text/vcard")
		if method == "REPORT" {
			req.Header.Set("Content-Type", "application/xml")
		}
		if tag != "" {
			req.Header.Set("If-Match", tag)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}
	const name = `N:Tree;Jane;Ann,Marie\,Jo;;`
	const address = `ADR:;;East\,West,North;City;;Z;UK`
	const birthday = "BDAY:1992-04-11"
	body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Jane Tree\r\n" + name + "\r\n" + address + "\r\n" + birthday + "\r\nEND:VCARD\r\n"
	created := request("PUT", body, "")
	if created.Code != 201 {
		t.Fatal(created.Code)
	}
	path = created.Header().Get("Location")
	read := func(n, a, day string) (string, string) {
		t.Helper()
		rec := request("GET", "", "")
		raw := rec.Body.String()
		query := `<C:addressbook-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:getetag/><C:address-data version="4.0"/></D:prop><D:href>` + path + `</D:href></C:addressbook-multiget>`
		report := request("REPORT", query, "")
		var data cardDAVMultigetReport
		if report.Code != 207 || xml.Unmarshal(report.Body.Bytes(), &data) != nil || len(data.Responses) != 1 {
			t.Fatalf("multiget status %d", report.Code)
		}
		prop := data.Responses[0].Propstat.Prop
		reported := strings.ReplaceAll(prop.AddressData, "\r", "")
		reported = strings.ReplaceAll(reported, "1992-04-", "199204")
		for _, expected := range []string{"VERSION:4.0", n, a, "BDAY:199204" + day} {
			if prop.ETag != rec.Header().Get("ETag") || !strings.Contains(reported, "\n"+expected+"\n") {
				t.Errorf("multiget expected %q in %q", expected, prop.AddressData)
			}
		}
		if rec.Code != 200 || rec.Header().Get("ETag") == "" || !strings.Contains(raw, "\r\n"+n+"\r\n") || !strings.Contains(raw, "\r\n"+a+"\r\n") || !strings.Contains(strings.ReplaceAll(raw, "-", ""), "BDAY:199204"+day) {
			t.Fatalf("expected %q %q day %s, got %q", n, a, day, raw)
		}
		t.Log(n, a, day)
		return raw, rec.Header().Get("ETag")
	}
	raw, tag := read(name, address, "11")
	edited := strings.Replace(strings.Replace(raw, "19920411", "19920412", 1), "1992-04-11", "1992-04-12", 1)
	if rec := request("PUT", edited, tag); rec.Code != 201 {
		t.Fatal(rec.Code)
	}
	raw, next := read(name, address, "12")
	if rec := request("PUT", body, tag); rec.Code != 412 {
		t.Fatal("stale", rec.Code)
	}
	read(name, address, "12")
	const single = `ADR:;;East\,West\,North;City;;Z;UK`
	const shorter = "N:Tree;Jane"
	if rec := request("PUT", strings.NewReplacer(name, shorter, address, single).Replace(raw), next); rec.Code != 201 {
		t.Fatal(rec.Code)
	}
	read(name, single, "12")
}

func TestDeviceNameSearchAfterCommit(t *testing.T) {
	db := testutil.SetupTestDB(t)
	app := echo.New()
	engine, err := search.NewBleveEngine(t.TempDir() + "/names.bleve")
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	index := services.NewSearchServiceWithDB(db, engine)
	SetupDAVRoutesWithServices(app, db, t.TempDir(), nil, index)
	user, email, password := createDAVHTTPTestUser(t, db)
	vault, _ := createDAVHTTPTestContact(t, db, user, "Oak", "Branch")
	path := "/dav/addressbooks/" + user + "/" + vault + "/new.vcf"
	id := ""
	for _, step := range []struct {
		method, name, condition string
		code                    int
		visible                 string
	}{
		{"PUT", "Rose", "", 201, "Rose"},
		{"PUT", "Cedar", `"stale"`, 412, "Rose"},
		{"PUT", "Cedar", "", 201, "Cedar"},
		{"DELETE", "", "", 204, ""},
	} {
		body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:" + step.name + "\r\nN:;;" + step.name + ";;\r\n"
		if id != "" {
			body += "UID:" + id + "\r\n"
		}
		req := httptest.NewRequest(step.method, path, strings.NewReader(body+"END:VCARD\r\n"))
		req.SetBasicAuth(email, password)
		req.Header.Set("Content-Type", "text/vcard")
		if step.condition != "" {
			req.Header.Set("If-Match", step.condition)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != step.code {
			t.Fatalf("%s %s status %d want %d", step.method, step.name, rec.Code, step.code)
		}
		if id == "" {
			path = rec.Header().Get("Location")
			id = strings.TrimSuffix(path[strings.LastIndex(path, "/")+1:], ".vcf")
			if id == "" {
				t.Fatal("missing device ID")
			}
		}
		for _, term := range []string{"Rose", "Cedar"} {
			hits, err := index.Search(vault, term, 1, 10)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s %d %s hits=%d want=%q", step.method, rec.Code, term, hits.Total, step.visible)
			if term == step.visible && (hits.Total != 1 || len(hits.Contacts) != 1 || hits.Contacts[0].ID != id) || term != step.visible && hits.Total != 0 {
				t.Errorf("incorrect device search for %s", term)
			}
		}
	}
}
