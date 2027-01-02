package services

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestDavDiscoveryCollectionPath(t *testing.T) {
	for _, tc := range []struct {
		name, book, file   string
		selected, fallback bool
	}{
		{"query", "/books/a%2Fb/?view=team/blue", "card.vcf", false, false},
		{"percent", "/books/100%25/", "card.vcf", false, false},
		{"fullQuery", "/books/100%25/", "100%25.vcf", false, true},
		{"selected", "/books/literal%252F/", "literal%252F.vcf", true, false},
		{"escapedSeparator", "/books/a%2Fb/Team%20A/", "literal%252F.vcf", false, false},
		{"escapedFilename", "/books/people/", "a%2Fb.vcf", false, false},
		{"discoveryChain", "/books/100%25/", "card.vcf", true, false},
		{"mixedEncoding", "/books/%E8%8A%B1/", "card.vcf", false, false},
		{"plain", "/books/people/", "card.vcf", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			var mu sync.Mutex
			var calls []string
			var discoveries, lists, queries, reads, removals int
			directory, query, hasQuery := strings.Cut(tc.book, "?")
			path := directory + tc.file
			if hasQuery {
				path += "?" + query
			}
			entry, principal, home := "/entry", "/member/", "/books/"
			if tc.name == "discoveryChain" {
				entry, principal, home = "/entry%2Fpoint", "/member%2Fteam/", "/books%252F/"
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				body, _ := io.ReadAll(r.Body)
				calls = append(calls, r.Method+" "+r.RequestURI)
				reply := func(href, prop, token string) {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusMultiStatus)
					fmt.Fprint(w, `<multistatus xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">`)
					if href != "" {
						fmt.Fprintf(w, `<response><href>%s</href><propstat><prop>%s</prop><status>HTTP/1.1 200 OK</status></propstat></response>`, href, prop)
					}
					if token != "" {
						fmt.Fprintf(w, "<sync-token>%s</sync-token>", token)
					}
					fmt.Fprint(w, "</multistatus>")
				}
				switch r.Method {
				case "PROPFIND":
					switch r.RequestURI {
					case entry:
						reply(entry, "<current-user-principal><href>"+principal+"</href></current-user-principal>", "")
					case principal:
						reply(principal, "<C:addressbook-home-set><href>"+home+"</href></C:addressbook-home-set>", "")
					case home:
						discoveries++
						reply("http://"+r.Host+tc.book, "<resourcetype><collection/><C:addressbook/></resourcetype><displayname>Friends</displayname>", "")
					default:
						t.Errorf("unexpected discovery %s", r.RequestURI)
						w.WriteHeader(404)
					}
				case "REPORT":
					if r.RequestURI != tc.book {
						t.Errorf("report reached %s, want %s", r.RequestURI, tc.book)
						w.WriteHeader(404)
						return
					}
					const tag = `<getetag>"spring"</getetag>`
					switch {
					case strings.Contains(string(body), "sync-collection"):
						lists++
						if tc.fallback && lists == 1 {
							w.WriteHeader(405)
							return
						}
						if strings.Contains(string(body), ">initial<") || strings.Contains(string(body), ">next<") {
							reply("", "", "next")
							return
						}
						listed := path
						if tc.name == "mixedEncoding" {
							listed = "/books/%e8%8A%b1/card.vcf"
						}
						reply(listed, tag, "initial")
						return
					case strings.Contains(string(body), "addressbook-multiget"):
						reads++
						requested := path
						if tc.name == "mixedEncoding" {
							requested = "/books/%e8%8A%b1/card.vcf"
						}
						if !strings.Contains(string(body), ">"+requested+"<") {
							t.Errorf("multiget changed %s: %s", path, body)
						}
					case strings.Contains(string(body), "addressbook-query"):
						queries++
					default:
						t.Errorf("unexpected report %s", body)
					}
					reply(path, tag+"<C:address-data>BEGIN:VCARD\nVERSION:3.0\nUID:calendar\nFN:Willow\nBDAY:1992-04-09\nEND:VCARD\n</C:address-data>", "")
				case "DELETE":
					if r.RequestURI != path || r.Header.Get("If-Match") != `"spring"` {
						t.Errorf("wrong conditional withdrawal at %s", r.RequestURI)
					}
					removals++
					w.WriteHeader(204)
				default:
					t.Error(r.Method)
					w.WriteHeader(405)
				}
			}))
			defer server.Close()
			defer func() { mu.Lock(); defer mu.Unlock(); t.Log(calls) }()
			input := dto.CreateDavSubscriptionRequest{URI: server.URL + entry, Username: "calendar", Password: "synthetic", SyncWay: SyncWayBoth}
			if tc.selected {
				result, err := pull.TestConnection(dto.TestDavConnectionRequest{URI: input.URI, Username: input.Username, Password: input.Password})
				checkDavPublication(t, err)
				if !result.Success || len(result.AddressBooks) != 1 {
					t.Fatalf("missing collection: %v", result.Error)
				}
				input.AddressBookPath = result.AddressBooks[0].Path
				if input.AddressBookPath != tc.book {
					t.Errorf("selection returned %q, want %q", input.AddressBookPath, tc.book)
				}
			}
			book, err := books.Create(vault, user, input)
			checkDavPublication(t, err)
			for attempt := range 3 {
				result, err := NewDavSyncService(pull.db, books, cards).SyncSubscription(t.Context(), book.ID, vault)
				checkDavPublication(t, err)
				var stored models.AddressBookSubscription
				checkDavPublication(t, pull.db.First(&stored, "id = ?", book.ID).Error)
				t.Logf("sync %d path=%q token=%q result=%+v", attempt, stored.AddressBookPath, ptrToStr(stored.DistantSyncToken), result)
				wantCreated := 0
				if attempt == 0 {
					wantCreated = 1
				}
				if stored.AddressBookPath != tc.book || result.Errors != 0 || result.Created != wantCreated || result.Updated+result.Deleted != 0 {
					t.Fatal("collection or contact changed across sync")
				}
				if attempt == 2 && ptrToStr(stored.DistantSyncToken) != "next" {
					t.Fatal("checkpoint was not reused")
				}
			}
			var state models.ContactSubscriptionState
			checkDavPublication(t, pull.db.First(&state, "address_book_subscription_id = ?", book.ID).Error)
			var birthday models.ContactImportantDate
			checkDavPublication(t, pull.db.First(&birthday, "contact_id = ?", state.ContactID).Error)
			if birthday.Year == nil || *birthday.Year != 1992 || birthday.Month == nil || *birthday.Month != 4 || birthday.Day == nil || *birthday.Day != 9 {
				t.Fatal("wrong birthday")
			}
			NewDavPushService(pull.db, books, cards).PushContactDelete(state.ContactID, vault)
			var left int64
			checkDavPublication(t, pull.db.Model(&models.ContactSubscriptionState{}).Count(&left).Error)
			mu.Lock()
			defer mu.Unlock()
			wantQueries := 0
			if tc.fallback {
				wantQueries = 1
			}
			if discoveries != 1 || lists != 3 || reads != 1 || queries != wantQueries || removals != 1 || left != 0 {
				t.Fatalf("discovery=%d listing=%d reads=%d full=%d removals=%d mappings=%d", discoveries, lists, reads, queries, removals, left)
			}
		})
	}
}

func TestDavDiscoveryRejectsForeignHref(t *testing.T) {
	for _, operation := range []string{"discovery", "listing", "query", "location"} {
		t.Run(operation, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const foreign = "https://other.invalid/books/card.vcf"
				if r.Method == "PUT" {
					w.Header().Set("Location", foreign)
					w.Header().Set("ETag", `"spring"`)
					w.WriteHeader(201)
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(207)
				fmt.Fprintf(w, `<multistatus xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><response><href>%s</href><propstat><prop><resourcetype><collection/><C:addressbook/></resourcetype><getetag>"spring"</getetag><C:address-data>BEGIN:VCARD
VERSION:3.0
UID:sample
FN:Willow
END:VCARD
</C:address-data></prop><status>HTTP/1.1 200 OK</status></propstat></response><sync-token>first</sync-token></multistatus>`, foreign)
			}))
			defer server.Close()
			client, err := (&DefaultCardDAVClientFactory{}).NewClient(server.URL, "", "", DavTLSConfig{})
			checkDavPublication(t, err)
			switch operation {
			case "discovery":
				_, err = client.FindAddressBooks(t.Context(), "/books/")
			case "listing":
				_, err = client.SyncCollection(t.Context(), "/books/", &carddav.SyncQuery{})
			case "query":
				_, err = client.QueryAddressBook(t.Context(), "/books/", &carddav.AddressBookQuery{})
			case "location":
				_, err = client.PutAddressObject(t.Context(), "/books/card.vcf", vcard.Card{"VERSION": {{Value: "3.0"}}, "FN": {{Value: "Willow"}}})
			}
			if !errors.Is(err, errDavObjectChanged) {
				t.Fatalf("expected foreign href rejection, got %v", err)
			}
			t.Log(err)
		})
	}
}

// A resource containing a slash and one containing the literal text "%2F"
// are distinct even when both come back in the same query response.
func TestDavDiscoveryDistinctObjectNames(t *testing.T) {
	const book = "/books/100%25/"
	paths := []string{book + "a%2Fb.vcf", book + "a%252Fb.vcf"}
	var mu sync.Mutex
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const card = "BEGIN:VCARD\nVERSION:3.0\nUID:test\nFN:Willow\nEND:VCARD\n"
		switch r.Method {
		case "GET", "PUT":
			mu.Lock()
			calls = append(calls, r.Method+" "+r.RequestURI)
			mu.Unlock()
			w.Header().Set("ETag", `"spring"`)
			if r.Method == "GET" {
				w.Header().Set("Content-Type", "text/vcard")
				fmt.Fprint(w, card)
			}
			return
		case "REPORT":
			if r.RequestURI != book {
				t.Errorf("cached percent requested as %s", r.RequestURI)
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			fmt.Fprint(w, `<multistatus xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">`)
			for _, p := range paths {
				fmt.Fprintf(w, `<response><href>%s</href><propstat><prop><getetag>"spring"</getetag><C:address-data>%s</C:address-data></prop><status>HTTP/1.1 200 OK</status></propstat></response>`, p, card)
			}
			fmt.Fprint(w, `</multistatus>`)
		default:
			t.Error(r.Method)
		}
	}))
	defer server.Close()
	client, err := new(DefaultCardDAVClientFactory).NewClient(server.URL, "", "", DavTLSConfig{})
	checkDavPublication(t, err)
	objs, err := client.QueryAddressBook(t.Context(), "/books/100%/", &carddav.AddressBookQuery{})
	checkDavPublication(t, err)
	sub := &models.AddressBookSubscription{URI: server.URL}
	if len(objs) != 2 {
		t.Fatal("expected two separate resources")
	}
	for i, obj := range objs {
		if sameDavObjectURI(sub, obj.Path, objs[1-i].Path) {
			t.Errorf("two objects share a mapping: %s", obj.Path)
		}
		got, err := client.GetAddressObject(t.Context(), obj.Path)
		checkDavPublication(t, err)
		written, err := client.PutAddressObject(t.Context(), obj.Path, got.Card)
		checkDavPublication(t, err)
		if got.Path != obj.Path || written.Path != obj.Path {
			t.Errorf("resource changed from %s to %s or %s", obj.Path, got.Path, written.Path)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(calls, " ") != "GET "+paths[0]+" PUT "+paths[0]+" GET "+paths[1]+" PUT "+paths[1] {
		t.Fatalf("resource calls %v", calls)
	}
	t.Log(calls)
}
