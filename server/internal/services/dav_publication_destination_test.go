package services

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

func TestDavPushOnlyBookChange(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, book string
		stored               bool
	}{
		{"account", "/people/", "", true},
		{"missing", "/people/", "", false},
		{"escaped", "/family%2Ffriends/Team%20A/", "", true},
		{"explicit", "/entry/", "/new/", true},
		{"explicitEscaped", "/entry/", "/new%2Fteam/", true},
		{"query", "/entry/", "/books/?view=team", true},
		{"queryMissing", "/entry/", "/a%2Fb/Team%20A/?view=blue%2Fgreen&order=1", false},
		{"endpointQuery", "/people/?view=team/blue/", "", true},
		{"endpointMissing", "/people/?view=team", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			collection := tc.book
			if collection == "" {
				collection = tc.endpoint
			}
			directory, query, hasQuery := strings.Cut(collection, "?")
			path := directory + id + ".vcf"
			if hasQuery {
				path += "?" + query
			}
			var mu sync.Mutex
			var calls []string
			var saved []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.Method+" "+r.RequestURI)
				account, _, _ := r.BasicAuth()
				if account == "original" && r.RequestURI == "/old/"+id+".vcf" && len(calls) == 1 && r.Method == "PUT" {
					w.Header().Set("ETag", `"old"`)
					w.WriteHeader(201)
					return
				}
				if account != "replacement" || r.RequestURI != path && !(r.Method == "REPORT" && r.RequestURI == collection) {
					t.Errorf("wrong destination for %s: %s", r.Method, r.RequestURI)
					w.WriteHeader(404)
					return
				}
				switch r.Method {
				case "PUT":
					body, err := io.ReadAll(r.Body)
					if err != nil || !strings.Contains(string(body), "UID:"+id) || !strings.Contains(strings.ReplaceAll(string(body), "-", ""), "BDAY:19920409") {
						t.Error("missing contact or birthday")
					}
					if len(saved) == 0 {
						if r.Header.Get("If-None-Match") != "*" || r.Header.Get("If-Match") != "" {
							t.Error("reused previous account version")
						}
						if len(calls) == 2 {
							if tc.stored {
								saved = body
							}
							w.WriteHeader(503)
							return
						}
						w.Header().Set("ETag", `"created"`)
						saved = body
						w.WriteHeader(201)
						return
					}
					if r.Header.Get("If-Match") != `"created"` {
						t.Error("update without recovered version")
					}
					w.Header().Set("ETag", `"updated"`)
					w.WriteHeader(204)
				case "GET":
					if len(saved) == 0 {
						w.WriteHeader(404)
						return
					}
					w.Header().Set("Content-Type", "text/vcard")
					w.Header().Set("ETag", `"created"`)
					_, _ = w.Write(saved)
				case "REPORT":
					body, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(body), id) {
						t.Error("expected targeted UID lookup")
					}
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(207)
					_, _ = io.WriteString(w, `<multistatus xmlns="DAV:"/>`)
				case "DELETE":
					if r.Header.Get("If-Match") != `"updated"` {
						t.Error("withdrawal without current version")
					}
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
			}))
			defer server.Close()
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + tc.endpoint, Username: "original", Password: "synthetic", SyncWay: SyncWayPush, AddressBookPath: "/old/"})
			checkDavPublication(t, err)
			push := NewDavPushService(db, books, cards)
			push.PushContactChange(id, vault)
			assertPublishedBirthday(t, db, id, book.ID, "/old/"+id+".vcf", "old")
			_, err = books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{Username: "replacement", AddressBookPath: tc.book})
			checkDavPublication(t, err)
			var old int64
			checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Count(&old).Error)
			if old != 0 {
				t.Fatal("old account mapping survived")
			}
			push.PushContactChange(id, vault)
			var state models.ContactSubscriptionState
			checkDavPublication(t, db.First(&state).Error)
			if !state.PendingCreate || state.CardDigest == "" || !state.PushRequested || state.PushLeaseUntil != nil {
				t.Fatal("unknown creation not recoverable")
			}
			for range 2 {
				checkDavPublication(t, NewDavSyncService(db, books, cards).SyncAllDue(t.Context()))
			}
			var confirmed models.ContactSubscriptionState
			checkDavPublication(t, db.First(&confirmed).Error)
			if hasQuery && (state.DistantURI != server.URL+path || confirmed.DistantURI != server.URL+path) {
				t.Fatal("query changed while recovering the mapping")
			}
			if confirmed.PendingCreate || confirmed.PushRequested || confirmed.CardDigest != "" || confirmed.PushLeaseUntil != nil || confirmed.DistantEtag != "created" || confirmed.ID != state.ID {
				t.Fatal("creation not confirmed exactly once")
			}
			push.PushContactChange(id, vault)
			push.PushContactDelete(id, vault)
			checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Count(&old).Error)
			want := []string{"PUT /old/" + id + ".vcf", "PUT " + path, "GET " + path}
			if !tc.stored {
				want = append(want, "REPORT "+collection, "PUT "+path)
			}
			want = append(want, "PUT "+path, "DELETE "+path)
			mu.Lock()
			defer mu.Unlock()
			t.Log(calls)
			if old != 0 || !slices.Equal(calls, want) {
				t.Fatalf("remaining mappings %d, want %v", old, want)
			}
		})
	}
}

func TestDavAnniversaryDuringPublication(t *testing.T) {
	for _, mode := range []string{"queued", "direct", "retry"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			destinations := map[string]string{}
			for _, path := range []string{"/family/", "/friends/"} {
				book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://dav.example" + path, Username: "calendar", Password: "synthetic", SyncWay: SyncWayPush, AddressBookPath: path})
				checkDavPublication(t, err)
				destinations[book.ID] = path + id + ".vcf"
			}
			dates := NewImportantDateService(db)
			dates.SetDavPushService(NewDavPushService(db, books, cards))
			interrupt := testutil.InterruptDavPublisher(t, db)
			var first, second string
			history := map[string][]string{}
			client := &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				cond := ctx.Value(davConditionKey{}).(*davWriteCondition)
				cond.sent = true
				if card.Value("UID") != id || card.Value("BDAY") != "1992-04-09" {
					t.Fatal("wrong contact or birthday")
				}
				history[path] = append(history[path], strings.ReplaceAll(card.Value("ANNIVERSARY"), "-", ""))
				if first == "" {
					first = path
					// Commit an exported child row after the first PUT has left.
					stop := interrupt()
					_, err := dates.Create(id, vault, dto.CreateImportantDateRequest{Label: "Anniversary", CalendarType: "gregorian", DatePrecision: "full", Year: new(2010), Month: new(5), Day: new(14)})
					checkDavPublication(t, err)
					stop()
				} else if second == "" {
					second = path
					if first == second {
						t.Fatal("first target retried before second target")
					}
					// Archive changes UpdatedAt without changing the exported card.
					_, err := NewContactService(db).ToggleArchive(id, vault, user)
					checkDavPublication(t, err)
					if mode == "retry" {
						cond.status = http.StatusTooManyRequests
						return nil, errors.New("publication deferred")
					}
				}
				if path == first && len(history[path]) == 2 {
					if cond.etag != "created" {
						t.Fatal("first book version lost")
					}
					return &carddav.AddressObject{Path: path, ETag: "updated"}, nil
				}
				if cond.etag != "" {
					t.Fatal("foreign version used for creation")
				}
				return &carddav.AddressObject{Path: path, ETag: "created"}, nil
			}}
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			if mode == "direct" {
				push.PushContactChange(id, vault)
			} else {
				requests, err := push.requestDavPushes([]string{id}, vault)
				checkDavPublication(t, err)
				if len(requests) != 1 || len(requests[0].mappings) != 2 {
					t.Fatal("expected two pending publications")
				}
				push.pushContactRevisions(id, vault, requests[0].mappings)
			}
			for range 2 {
				restart := NewDavSyncService(db, books, cards)
				restart.SetClientFactory(factory)
				checkDavPublication(t, restart.SyncAllDue(t.Context()))
			}
			var states []models.ContactSubscriptionState
			checkDavPublication(t, db.Find(&states).Error)
			if len(states) != 2 {
				t.Fatal("missing target")
			}
			for _, s := range states {
				t.Logf("path=%s anniversary=%q pending=%t", s.DistantURI, history[s.DistantURI], s.PushRequested)
				if s.DistantURI != destinations[s.AddressBookSubscriptionID] || s.PendingCreate || s.PushRequested || s.PushLeaseUntil != nil || s.CardDigest != "" || s.ContactID != id || !strongDavRevision(s.DistantEtag) {
					t.Error("wrong final publication state")
				}
			}
			wantSecond := []string{"20100514"}
			if mode == "retry" {
				wantSecond = append(wantSecond, "20100514")
			}
			if !slices.Equal(history[first], []string{"", "20100514"}) || !slices.Equal(history[second], wantSecond) {
				t.Fatal("lost or repeated anniversary publication")
			}
		})
	}
}

// An absolute address in an old mapping must never become a path in
// another account's collection, even when both have the same filename.
func TestDavPublicationOrigin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected %s to the configured server", r.Method)
		w.WriteHeader(404)
	}))
	defer server.Close()
	client, err := new(DefaultCardDAVClientFactory).NewClient(server.URL+"/people/", "calendar", "synthetic", DavTLSConfig{})
	checkDavPublication(t, err)
	const foreign = "https://other.invalid/people/contact.vcf"
	if err := client.RemoveAll(t.Context(), foreign); !errors.Is(err, errDavObjectChanged) {
		t.Errorf("foreign deletion returned %v", err)
	}
	if _, err := client.GetAddressObject(t.Context(), foreign); !errors.Is(err, errDavObjectChanged) {
		t.Errorf("foreign read returned %v", err)
	}
	if _, err := client.PutAddressObject(t.Context(), foreign, vcard.Card{"VERSION": {{Value: "4.0"}}, "FN": {{Value: "River"}}}); !errors.Is(err, errDavObjectChanged) {
		t.Errorf("foreign write returned %v", err)
	}
	if _, err := client.QueryAddressBook(t.Context(), foreign, &carddav.AddressBookQuery{}); !errors.Is(err, errDavObjectChanged) {
		t.Errorf("foreign query returned %v", err)
	}
}

// SyncCollection returns URL.Path, so a percent sign in a returned
// filename has already been decoded once by go-webdav.
func TestDavPublishedObjectFilename(t *testing.T) {
	for _, name := range []string{"literal%252Fname.vcf", "100%25.vcf"} {
		t.Run(name, func(t *testing.T) {
			path := "/people/" + name
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case "REPORT":
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(207)
					_, _ = io.WriteString(w, `<multistatus xmlns="DAV:"><response><href>`+path+`</href><propstat><prop><getetag>"original"</getetag></prop><status>HTTP/1.1 200 OK</status></propstat></response><sync-token>after</sync-token></multistatus>`)
				case "DELETE":
					if r.RequestURI != path {
						t.Errorf("withdrawal changed filename to %s, want %s", r.RequestURI, path)
					}
					w.WriteHeader(204)
				default:
					t.Error(r.Method)
				}
			}))
			defer server.Close()
			client, err := new(DefaultCardDAVClientFactory).NewClient(server.URL, "calendar", "synthetic", DavTLSConfig{})
			checkDavPublication(t, err)
			listing, err := client.SyncCollection(t.Context(), "/people/", &carddav.SyncQuery{})
			checkDavPublication(t, err)
			if len(listing.Updated) != 1 {
				t.Fatal("missing listing")
			}
			checkDavPublication(t, client.RemoveAll(t.Context(), listing.Updated[0].Path))
		})
	}
}
