package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

const cedarResource = "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:cedar\r\nFN:Cedar &\r\n  Willow\r\nBDAY:19920411\r\nEND:VCARD\r\n"
const willowResource = "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:willow\r\nFN:Willow\r\nEND:VCARD\r\n"

func davAddressResult(path, tag, data string) string {
	return fmt.Sprintf(`<d:response><d:href>%s</d:href><d:propstat><d:prop><d:getetag>%s</d:getetag><c:address-data>%s</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, path, tag, strings.ReplaceAll(data, "&", "&amp;"))
}

func writeDavAddressResults(w http.ResponseWriter, results string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusMultiStatus)
	fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav">`+results+`</d:multistatus>`)
}

func TestDavAddressResourceReadback(t *testing.T) {
	const path = "/people/cedar.vcf"
	for _, scenario := range []string{"single", "multiple", "truncated", "trailing", "grouped-end", "alien-response", "weak", "partial", "duplicate-version", "duplicate-data", "duplicate-href", "separate"} {
		t.Run(scenario, func(t *testing.T) {
			data, tag := cedarResource, `"current"`
			switch scenario {
			case "single":
				data = "\r\n" + data + "\r\n"
			case "multiple":
				data += willowResource
			case "truncated":
				data += "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:willow\r\n"
			case "trailing":
				data += "partial content"
			case "grouped-end":
				data = strings.Replace(data, "END:VCARD", "item.END:VCARD\r\nEMAIL:second@example.org\r\nEND:VCARD", 1)
			case "weak":
				tag = `W/"current"`
			}
			reply := davAddressResult(path, tag, data)
			switch scenario {
			case "alien-response":
				reply = strings.ReplaceAll(reply, "d:response", "c:response")
			case "duplicate-version":
				reply = strings.Replace(reply, "</d:getetag>", `</d:getetag><d:getetag>"other"</d:getetag>`, 1)
			case "duplicate-data":
				reply = strings.Replace(reply, "</c:address-data>", "</c:address-data><c:address-data>"+willowResource+"</c:address-data>", 1)
			case "duplicate-href":
				reply += davAddressResult(path, `"other"`, willowResource)
			case "separate":
				reply += davAddressResult("/people/willow.vcf", `"other"`, willowResource)
			case "partial":
				reply = strings.Replace(reply, "<c:address-data>", "<c:address-data><c:invalid/>", 1)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					w.Header().Set("Content-Type", "text/vcard")
					w.Header().Set("ETag", tag)
					if scenario == "duplicate-version" {
						w.Header().Add("ETag", `"other"`)
					}
					if scenario == "partial" {
						w.WriteHeader(http.StatusPartialContent)
					}
					fmt.Fprint(w, data)
					return
				}
				writeDavAddressResults(w, reply)
			}))
			defer server.Close()
			client, err := (&DefaultCardDAVClientFactory{}).NewClient(server.URL, "", "", DavTLSConfig{})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if scenario != "separate" && scenario != "duplicate-data" && scenario != "duplicate-href" && scenario != "alien-response" {
				state := models.ContactSubscriptionState{DistantURI: path, DistantEtag: "old", RejectedEtag: "current"}
				_, condition, err := conditionalDavWrite(ctx, client, &models.AddressBookSubscription{URI: server.URL, AddressBookPath: "/people/"}, state, "cedar", nil, false)
				if scenario == "single" {
					if err != nil || condition.etag != "current" {
						t.Fatalf("single GET: %+v %v", condition, err)
					}
				} else if err == nil || condition.etag != "" {
					t.Errorf("GET used %q for ambiguous resource", condition.etag)
				}
			}
			for _, method := range []string{"query", "multiget"} {
				var rows []carddav.AddressObject
				if method == "query" {
					rows, err = client.QueryAddressBook(ctx, "/people/", &carddav.AddressBookQuery{DataRequest: carddav.AddressDataRequest{AllProp: true}})
				} else {
					paths := []string{path}
					if scenario == "separate" {
						paths = append(paths, "/people/willow.vcf")
					}
					rows, err = client.MultiGetAddressBook(ctx, "/people/", &carddav.AddressBookMultiGet{Paths: paths, DataRequest: carddav.AddressDataRequest{AllProp: true}})
				}
				if scenario != "single" && scenario != "separate" {
					if err == nil {
						t.Errorf("%s accepted ambiguous resource", method)
					}
					continue
				}
				want := 1
				if scenario == "separate" {
					want = 2
				}
				if err != nil || len(rows) != want || rows[0].ETag != "current" || rows[0].Card.Value("FN") != "Cedar & Willow" || want == 2 && (rows[1].ETag != "other" || rows[1].Card.Value("UID") != "willow") {
					t.Errorf("%s single-card resources: %+v, %v", method, rows, err)
				}
			}
		})
	}
}

func TestDavIncompleteRenameKeepsCheckpoint(t *testing.T) {
	syncer, books, _, vault, user, _ := setupDavSyncTest(t)
	db := syncer.db
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeDavAddressResults(w, davAddressResult("/people/new.vcf", `"new"`, cedarResource+willowResource))
	}))
	defer server.Close()
	client, err := (&DefaultCardDAVClientFactory{}).NewClient(server.URL, "", "", DavTLSConfig{})
	check(err)
	sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/people/", Username: "synthetic", Password: "synthetic"})
	check(err)
	check(db.Model(&models.AddressBookSubscription{}).Where("id=?", sub.ID).Updates(map[string]any{"distant_sync_token": "before", "address_book_path": "/people/"}).Error)
	old := models.Contact{VaultID: vault, FirstName: new("Cedar"), DistantUUID: new("cedar"), DistantURI: new("/people/old.vcf"), DistantEtag: new("old")}
	check(db.Create(&old).Error)
	check(upsertContactSubscriptionState(db, old.ID, sub.ID, *old.DistantURI, "old"))
	syncer.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{SyncToken: "after", Updated: []carddav.AddressObject{{Path: "/people/new.vcf"}}, Deleted: []string{*old.DistantURI}}, nil
		},
		multiGetFn: client.MultiGetAddressBook,
	}})
	result, err := syncer.SyncSubscription(context.Background(), sub.ID, vault)
	check(err)
	var stored models.AddressBookSubscription
	check(db.First(&stored, "id=?", sub.ID).Error)
	var state models.ContactSubscriptionState
	check(db.First(&state, "contact_id=?", old.ID).Error)
	if result.Errors == 0 || ptrToStr(stored.DistantSyncToken) != "before" || state.DistantURI != *old.DistantURI || state.DistantEtag != "old" {
		t.Fatalf("partial rename applied: %+v token=%s path=%s", result, ptrToStr(stored.DistantSyncToken), state.DistantURI)
	}
}
