package dav

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/services"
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
	read := func(expected, day string) {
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
		t.Logf("%s expected N=%q day=%s response=%q", db.Dialector.Name(), expected, day, raw)
		if !strings.Contains(raw, "\r\nN:"+expected+"\r\n") || strings.ReplaceAll(card.Value("BDAY"), "-", "") != "199204"+day {
			t.Error("incorrect name or birthday")
		}
	}
	const original = `Grove\;West;June;Rose;Dr;II`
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
	read(";June;Mary;Rev;IV", "15")
}
