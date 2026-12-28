package dav

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

func TestDeviceBirthdayOwnership(t *testing.T) {
	t.Run("text_note", func(t *testing.T) { checkDeviceBirthdayOwnership(t, false) })
	t.Run("encoded_parameter", func(t *testing.T) { checkDeviceBirthdayOwnership(t, true) })
}

func checkDeviceBirthdayOwnership(t *testing.T, withEncodedParameter bool) {
	app, db := setupDAVHTTPTestWithDB(t)
	user, email, password := createDAVHTTPTestUser(t, db)
	vault, id := createDAVHTTPTestContact(t, db, user, "Rowan", "House")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var birth models.ContactImportantDateType
	check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
	date, err := services.NewImportantDateService(db).Create(id, vault, dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Label: "Birthday", DatePrecision: "full", CalendarType: "gregorian", Year: new(1992), Month: new(4), Day: new(11), RemindMe: new(true)})
	check(err)
	// The subscription UID and the UID exposed on this device are distinct.
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "REPORT" {
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(405)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(207)
		fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>/people/ash.vcf</d:href><d:propstat><d:prop><d:getetag>"ash"</d:getetag><c:address-data>BEGIN:VCARD
VERSION:4.0
UID:remote-ash
FN:Ash
END:VCARD
</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response><d:sync-token>after</d:sync-token></d:multistatus>`)
	}))
	defer remote.Close()
	books := services.NewDavClientService(db, "synthetic")
	sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: remote.URL + "/", Username: "garden", Password: "synthetic", SyncWay: services.SyncWayPull, AddressBookPath: "/people/"})
	check(err)
	result, err := services.NewDavSyncService(db, books, services.NewVCardService(db)).SyncSubscription(t.Context(), sub.ID, vault)
	check(err)
	if result.Created != 1 || result.Errors != 0 {
		t.Fatal(result)
	}
	var peer models.Contact
	check(db.First(&peer, "distant_uuid=?", "remote-ash").Error)
	var mapping models.ContactSubscriptionState
	check(db.First(&mapping, "contact_id=?", peer.ID).Error)
	_, err = services.NewCardDAVMemberSyncService(db).Update(vault, user, dto.UpdateCardDAVMemberSyncRequest{Match: "all", SyncFields: []string{"birthday"}})
	check(err)
	send := func(target, body, tag string) *httptest.ResponseRecorder {
		method := "GET"
		if body != "" {
			method = "PUT"
		}
		req := httptest.NewRequest(method, "/dav/addressbooks/"+user+"/"+vault+"/"+target+".vcf", strings.NewReader(body))
		req.SetBasicAuth(email, password)
		req.Header.Set("Content-Type", "text/vcard")
		if tag != "" {
			req.Header.Set("If-Match", tag)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		return w
	}
	read := func(target string) (vcard.Card, string) {
		r := send(target, "", "")
		c, err := vcard.NewDecoder(r.Body).Decode()
		check(err)
		if r.Code != 200 || r.Header().Get("ETag") == "" || c.Value("UID") != target {
			t.Fatal("invalid GET", r.Code, c)
		}
		return c, r.Header().Get("ETag")
	}
	original, tag := read(id)
	other, peerTag := read(peer.ID)
	var reminder models.ContactReminder
	check(db.First(&reminder, "important_date_id=?", date.ID).Error)
	pending := func() []models.ContactReminderScheduled {
		var rows []models.ContactReminderScheduled
		check(db.Find(&rows, "triggered_at IS NULL AND contact_reminder_id=?", reminder.ID).Error)
		return rows
	}
	start := pending()
	if len(start) != 1 || start[0].ScheduledAt.Day() != 11 || other.Value("UID") == "remote-ash" {
		t.Fatal("incorrect starting state")
	}
	replace := func(uid, property, match string) int {
		body := "BEGIN:VCARD\r\nVERSION:4.0\r\nitem1.UID:" + uid[:8] + "\r\n " + uid[8:] + "\r\nFN:Elm\r\nN:;Elm;;;\r\n" + property + "\r\nEND:VCARD\r\n"
		code := send(id, body, match).Code
		t.Logf("%s target=%s UID=%s field=%q status=%d", db.Dialector.Name(), id, uid, property, code)
		return code
	}
	if replace(peer.ID, "", `"stale"`) != 412 {
		t.Error("lost conditional status")
	}
	const note = "\r\nNOTE:data:image/jpeg;base64,QUJ=REU="
	const incomplete = "item8.PHOTO;VALUE=uri:data:image/png;name=A%3Bbase64;size;base64,+/8%3D"
	const filtered = "item9.PHOTO;VALUE=\"UrI\":DaTa:image/png;base64,+/8%3D" + note
	const photo = "item5.PHOTO;VALUE=uri:DaTa:image/png;BaSe64,+/8\r\n "
	for _, tc := range []struct{ uid, field string }{
		{id, strings.Replace(filtered, "UrI", "TeXt", 1)},
		{id, "PHOTO;VALUE=binary:data:image/jpeg;base64,QUJ=REU="},
		{id, "PHOTO;VALUE=text:data:image/jpeg;base64,QUJ=REU="},
		{id, "PHOTO;VALUE=uri:data:image/png;base64,+/8%253D"},
		{id, "VERSION;CHARSET=US-ASCII:4.0"},
		{peer.ID, ""}, {id, "PHOTO;ENCODING:QUJ"}, {id, "BDAY;ENCODING:20240815"}, {id, "item2.BDAY;cAlScAlE;VALUE=date:20240815"}, {id, "PHOTO:data:image/jpeg;base64,QUJ=REU="}, {id, photo + "%3DAA%3D%3D"},
	} {
		code := replace(tc.uid, tc.field, tag)
		after, now := read(id)
		if code/100 != 4 || now != tag || !reflect.DeepEqual(original, after) || !reflect.DeepEqual(start, pending()) {
			t.Fatalf("unsafe replacement %s %q status=%d tag=%q birthday=%q", tc.uid, tc.field, code, now, after.Value("BDAY"))
		}
	}
	if withEncodedParameter {
		if replace(id, filtered+"\r\nBDAY:19920411", tag)/100 != 2 {
			t.Fatal("valid filtered photo rejected")
		}
		_, tag = read(id)
	}
	if replace(id, photo+"AAA%3D%3D\r\nBDAY:19920411", tag)/100 != 2 {
		t.Fatal("valid folded data URI rejected")
	}
	_, tag = read(id)
	if replace(id, "item2.BDAY;cAlScAlE=gregorian;VALUE=date:20240815", tag)/100 != 2 {
		t.Fatal("valid date rejected")
	}
	edited, next := read(id)
	rows := pending()
	var updated models.ContactReminder
	check(db.First(&updated, "important_date_id=?", date.ID).Error)
	if next == tag || strings.ReplaceAll(edited.Value("BDAY"), "-", "") != "20240815" || updated.ID != reminder.ID || len(rows) != 1 || rows[0].ScheduledAt.Month() != 8 || rows[0].ScheduledAt.Day() != 15 {
		t.Fatal("incorrect reschedule", edited, rows)
	}
	if replace(id, strings.Replace(filtered, "UrI", "TeXt", 1), next)/100 != 4 {
		t.Fatal("accepted conflicting photo type")
	}
	if after, current := read(id); current != next || !reflect.DeepEqual(edited, after) || !reflect.DeepEqual(rows, pending()) {
		t.Fatal("invalid replacement changed the current revision")
	}
	// Photo is excluded by the member filter. An incomplete card still
	// cannot authorize omission of the visible birthday.
	for _, property := range []string{incomplete,
		"item7.PHOTO;VALUE=uri:data:image/png;name=A%ZZB;base64,QUJD",
		"LOGO:data:image/png;base64 ,QUJD",
		"PHOTO;VALUE=uri:images/portrait",
		"SOUND:https://example.org/file?clip=%2G",
		"LOGO:https://a@b@gallery.example.org/drawing",
		"PHOTO;ENCODING=b:QUJD",
	} {
		t.Run(property, func(t *testing.T) {
			if code := replace(id, property, next); code != 400 {
				t.Errorf("invalid media returned %d", code)
			}
			after, current := read(id)
			also, later := read(peer.ID)
			var states []models.ContactSubscriptionState
			check(db.Find(&states).Error)
			if current != next || !reflect.DeepEqual(after, edited) || !reflect.DeepEqual(rows, pending()) || later != peerTag || !reflect.DeepEqual(other, also) || len(states) != 1 || !reflect.DeepEqual(states[0], mapping) {
				t.Error("malformed media changed birthday, schedule, peer or publication")
			}
		})
	}
	valid := filtered
	if withEncodedParameter {
		valid = strings.Replace(incomplete, ";size;", ";size=2;", 1)
	}
	if replace(id, valid, next)/100 != 2 || replace(id, valid, next) != 412 {
		t.Fatal("legal omission rejected")
	}
	final, last := read(id)
	var count int64
	for _, table := range []any{&models.ContactReminder{}, &models.ContactImportantDate{}} {
		check(db.Model(table).Where("contact_id=?", id).Count(&count).Error)
		if count != 0 {
			t.Fatal("birthday not cleared")
		}
	}
	also, later := read(peer.ID)
	var states []models.ContactSubscriptionState
	check(db.Find(&states).Error)
	if last == next || final.Value("BDAY") != "" || len(pending()) != 0 || later != peerTag || !reflect.DeepEqual(other, also) || len(states) != 1 || !reflect.DeepEqual(states[0], mapping) {
		t.Fatal("wrong revision or subscription changed", states)
	}
}

// A client can start a conditional upload before a different contact
// changes address books. The commit must use the current book membership.
func TestDeviceBirthdayDuringPeerMove(t *testing.T) {
	app, db := setupDAVHTTPTestWithDB(t)
	user, email, password := createDAVHTTPTestUser(t, db)
	vault, _ := createDAVHTTPTestContact(t, db, user, "Oak", "Branch")
	other, peer := createDAVHTTPTestContact(t, db, user, "Hidden", "")
	root := "/dav/addressbooks/" + user + "/" + vault + "/"
	request := func(method, path, tag string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, body)
		req.SetBasicAuth(email, password)
		req.Header.Set("Content-Type", "text/vcard")
		if tag != "" {
			req.Header.Set("If-Match", tag)
		}
		response := httptest.NewRecorder()
		app.ServeHTTP(response, req)
		return response
	}
	card := func(uid, extra string) string {
		if uid != "" {
			uid = "UID:" + uid + "\r\n"
		}
		return "BEGIN:VCARD\r\nVERSION:3.0\r\n" + uid + "FN:Elm Grove\r\nN:Grove;Elm;;;\r\n" + extra + "END:VCARD\r\n"
	}
	created := request("PUT", root+"new.vcf", "", strings.NewReader(card("", "BDAY:2004-02-29\r\n")))
	path := created.Header().Get("Location")
	if created.Code != 201 || path == "" {
		t.Fatal("no UID create", created.Code)
	}
	if err := setMembersPresenceFilter(db, vault, "all", []string{"last_name"}); err != nil {
		t.Fatal(err)
	}
	get := func() (string, string, string) {
		r := request("GET", path, "", nil)
		c, err := vcard.NewDecoder(r.Body).Decode()
		if r.Code != 200 || err != nil || c.Value("UID") == "" || r.Header().Get("ETag") == "" {
			t.Fatal("device read", r.Code, err)
		}
		return c.Value("UID"), r.Header().Get("ETag"), strings.ReplaceAll(c.Value("BDAY"), "-", "")
	}
	id, first, bday := get()
	if bday != "20040229" || request("PUT", path, first, strings.NewReader(card(id, "BDAY:2004-03-02\r\n"))).Code != 201 {
		t.Fatal("own UID update")
	}
	_, tag, bday := get()
	if tag == first || bday != "20040302" || request("PUT", path, first, strings.NewReader(card(peer, ""))).Code != 412 {
		t.Fatal("lost stale revision protection")
	}
	moveDuringPut := func(from, to string) *httptest.ResponseRecorder {
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		finished := make(chan *httptest.ResponseRecorder, 1)
		go func() { finished <- request("PUT", path, tag, reader) }()
		if _, err := io.WriteString(writer, strings.TrimSuffix(card(peer, ""), "END:VCARD\r\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := services.NewContactMoveService(db).Move(peer, from, to, user); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, "END:VCARD\r\n"); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		return <-finished
	}
	arrived := moveDuringPut(other, vault)
	if arrived.Code != 409 || strings.Contains(arrived.Body.String(), "Hidden") || request("GET", root+peer+".vcf", "", nil).Code != 404 {
		t.Fatal("hidden UID not protected", arrived.Code)
	}
	if got, etag, date := get(); got != id || etag != tag || date != bday {
		t.Fatal("target changed during conflict")
	}
	if conflict := request("PUT", root+"second.vcf", "", strings.NewReader(card(peer, ""))); conflict.Code != 409 {
		t.Fatal("occupied UID on create", conflict.Code)
	}
	departed := moveDuringPut(vault, other)
	got, last, date := get()
	t.Logf("%s no UID=%d stale=412 arrival=%d departure=%d final=%q", db.Dialector.Name(), created.Code, arrived.Code, departed.Code, date)
	if departed.Code != 201 || got != id || last == tag || date != "" {
		t.Fatal("cross-book identity blocked ordinary omission")
	}
	var hidden models.Contact
	if err := db.First(&hidden, "id=?", peer).Error; err != nil || hidden.VaultID != other || hidden.FirstName == nil || *hidden.FirstName != "Hidden" {
		t.Fatal("wrong contact updated", err)
	}
}
