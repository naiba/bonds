package dav

import (
	"context"
	"mime"
	"net/http"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/caldav"
	"github.com/emersion/go-webdav/carddav"
	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

const utf8Charset = "utf-8"

// SetupDAVRoutes registers CardDAV and CalDAV routes on the Echo instance.
func SetupDAVRoutes(e *echo.Echo, db *gorm.DB, uploadDir string, authOptions ...AuthOption) {
	SetupDAVRoutesWithPush(e, db, uploadDir, nil, authOptions...)
}

// SetupDAVRoutesWithPush shares the application's contact operation locks
// between REST mutations and changes committed by device clients.
func SetupDAVRoutesWithPush(e *echo.Echo, db *gorm.DB, uploadDir string, push *services.DavPushService, authOptions ...AuthOption) {
	SetupDAVRoutesWithServices(e, db, uploadDir, push, nil, authOptions...)
}

func SetupDAVRoutesWithServices(e *echo.Echo, db *gorm.DB, uploadDir string, push *services.DavPushService, index *services.SearchService, authOptions ...AuthOption) {
	cardBackend := NewCardDAVBackend(db, uploadDir)
	cardBackend.search = index
	calBackend := NewCalDAVBackend(db)
	cardBackend.push, calBackend.push = push, push

	cardHandler := newCardDAVHandler(cardBackend)
	calHandler := newCalDAVHandler(calBackend)

	authMw := BasicAuthMiddleware(db, authOptions...)

	davHandler := authMw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.Contains(path, "/addressbooks/") {
			// go-webdav emits bare text/vcard; declare UTF-8 explicitly so iOS
			// does not mojibake non-ASCII contact names during CardDAV sync.
			vcardWriter := newVCardContentTypeResponseWriter(w)
			cardHandler.ServeHTTP(vcardWriter, r)
			vcardWriter.normalizeVCardContentType()
		} else if strings.Contains(path, "/calendars/") {
			calHandler.ServeHTTP(w, r)
		} else if strings.Contains(path, "/principals/") {
			serveDAVPrincipal(w, r, cardBackend, calBackend)
		} else {
			// Default: serve CardDAV for discovery
			cardHandler.ServeHTTP(w, r)
		}
	}))

	// Mount under /dav/*
	davGroup := e.Group("/dav")
	davGroup.Any("/*", echo.WrapHandler(davHandler))
	davGroup.Any("", echo.WrapHandler(davHandler))

	// Well-known discovery endpoints
	e.Any("/.well-known/carddav", func(c *echo.Context) error {
		return c.Redirect(http.StatusMovedPermanently, "/dav/")
	})
	e.Any("/.well-known/caldav", func(c *echo.Context) error {
		return c.Redirect(http.StatusMovedPermanently, "/dav/")
	})
}

func davHeaderCondition(r *http.Request, key string) webdav.ConditionalMatch {
	lines := r.Header.Values(key)
	if len(lines) == 0 {
		return ""
	}
	value := strings.Trim(strings.Join(lines, ","), " \t")
	if value == "" {
		return " " // Present but empty must not become unconditional.
	}
	return webdav.ConditionalMatch(value)
}

type calendarWriteConditions struct{}

func newCalDAVHandler(backend *CalDAVBackend) http.Handler {
	handler := &caldav.Handler{Backend: backend, Prefix: "/dav"}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// go-webdav reads only the first header line for PUT and passes
		// no conditions for DELETE. Preserve all field lines until the write.
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			conditions := &caldav.PutCalendarObjectOptions{
				IfMatch:     davHeaderCondition(r, "If-Match"),
				IfNoneMatch: davHeaderCondition(r, "If-None-Match"),
			}
			r = r.WithContext(context.WithValue(r.Context(), calendarWriteConditions{}, conditions))
		}
		handler.ServeHTTP(w, r)
	})
}

type vCardContentTypeResponseWriter struct {
	http.ResponseWriter
}

func newVCardContentTypeResponseWriter(w http.ResponseWriter) *vCardContentTypeResponseWriter {
	return &vCardContentTypeResponseWriter{ResponseWriter: w}
}

func (w *vCardContentTypeResponseWriter) WriteHeader(statusCode int) {
	w.normalizeVCardContentType()
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *vCardContentTypeResponseWriter) Write(body []byte) (int, error) {
	w.normalizeVCardContentType()
	return w.ResponseWriter.Write(body)
}

func (w *vCardContentTypeResponseWriter) normalizeVCardContentType() {
	contentType := w.Header().Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != vcard.MIMEType {
		return
	}
	if _, hasCharset := params["charset"]; hasCharset {
		return
	}
	params["charset"] = utf8Charset
	w.Header().Set("Content-Type", mime.FormatMediaType(mediaType, params))
}

func serveDAVPrincipal(w http.ResponseWriter, r *http.Request, cardBackend *CardDAVBackend, calBackend *CalDAVBackend) {
	if r.Method == http.MethodOptions {
		w.Header().Add("DAV", "1, 3, addressbook, calendar-access")
		w.Header().Add("Allow", "OPTIONS, PROPFIND, REPORT, DELETE, MKCOL")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	principalPath, err := cardBackend.CurrentUserPrincipal(r.Context())
	if err != nil {
		http.Error(w, "dav: failed to determine current user principal", http.StatusInternalServerError)
		return
	}
	addressBookHomeSetPath, err := cardBackend.AddressBookHomeSetPath(r.Context())
	if err != nil {
		http.Error(w, "dav: failed to determine address book home set", http.StatusInternalServerError)
		return
	}
	calendarHomeSetPath, err := calBackend.CalendarHomeSetPath(r.Context())
	if err != nil {
		http.Error(w, "dav: failed to determine calendar home set", http.StatusInternalServerError)
		return
	}

	webdav.ServePrincipal(w, r, &webdav.ServePrincipalOptions{
		CurrentUserPrincipalPath: principalPath,
		HomeSets: []webdav.BackendSuppliedHomeSet{
			carddav.NewAddressBookHomeSet(addressBookHomeSetPath),
			caldav.NewCalendarHomeSet(calendarHomeSetPath),
		},
		Capabilities: []webdav.Capability{
			carddav.CapabilityAddressBook,
			caldav.CapabilityCalendar,
		},
	})
}
