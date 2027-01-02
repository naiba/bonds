package dav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"io"
	"mime"
	"net/http"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/services"
)

type cardDAVReportDataRequestedKey struct{}
type cardDAVDeleteConditions struct{}
type cardDAVPublicationSource struct{}
type cardDAVReportHeaders struct{}

// REPORT bodies contain selectors and filters, not uploaded cards. Allow a
// base64 filter for the largest supported (10 MiB) photo plus XML overhead,
// while bounding both preparse storage and replay. Large multigets can be split.
const maxCardDAVReportBytes = 16 << 20

func newCardDAVHandler(backend carddav.Backend) http.Handler {
	handler := &carddav.Handler{Backend: backend, Prefix: "/dav"}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The library drops DELETE headers. Keep every line until the
		// current member representation is available under the contact lock.
		if r.Method == http.MethodDelete {
			options := &carddav.PutAddressObjectOptions{
				IfMatch:     davHeaderCondition(r, "If-Match"),
				IfNoneMatch: davHeaderCondition(r, "If-None-Match"),
			}
			r = r.WithContext(context.WithValue(r.Context(), cardDAVDeleteConditions{}, options))
		}
		// go-webdav calls Decode just once, even if another card follows.
		if r.Method == http.MethodPut && r.Body != nil {
			r.Body = vcard.SingleCardBody{ReadCloser: r.Body}
			source := r.Header.Get(services.DavPublicationHeader)
			if token, err := hex.DecodeString(source); err == nil && len(token) == sha256.Size {
				r = r.WithContext(context.WithValue(r.Context(), cardDAVPublicationSource{}, source))
			}
		}
		if r.Method == "REPORT" && r.Body != nil {
			// Subscribers that pull before their first edit need the same
			// identity convention as subscribers that create by PUT.
			w.Header().Set(services.DavPublicationHeader, services.DavStableContactID)
			r = r.WithContext(context.WithValue(r.Context(), cardDAVReportHeaders{}, w.Header()))
			// Preserve the library's early protocol rejection: invalid media types
			// must not cause us to consume or buffer an attacker-controlled body.
			mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || (mediaType != "application/xml" && mediaType != "text/xml") {
				http.Error(w, "carddav: expected application/xml or text/xml REPORT", http.StatusBadRequest)
				return
			}
			if r.ContentLength > maxCardDAVReportBytes {
				http.Error(w, "carddav: REPORT body exceeds 16 MiB", http.StatusRequestEntityTooLarge)
				return
			}
			// Check actual bytes as well as Content-Length, including chunked
			// bodies and bytes after the XML root. Never replay an unbounded tail.
			body, err := io.ReadAll(io.LimitReader(r.Body, maxCardDAVReportBytes+1))
			if len(body) > maxCardDAVReportBytes {
				http.Error(w, "carddav: REPORT body exceeds 16 MiB", http.StatusRequestEntityTooLarge)
				return
			}
			if err != nil {
				http.Error(w, "carddav: cannot read REPORT body", http.StatusBadRequest)
				return
			}
			// go-webdav decodes absent address-data and <address-data/> into
			// the same zero value. Preserve presence before that information is
			// lost, so metadata queries can release photos after filtering.
			var report struct {
				XMLName xml.Name
				Prop    struct {
					AddressData *struct{} `xml:"urn:ietf:params:xml:ns:carddav address-data"`
				} `xml:"DAV: prop"`
			}
			err = xml.NewDecoder(bytes.NewReader(body)).Decode(&report)
			// Replay the bounded original bytes. The
			// DAV handler remains responsible for validation and error responses.
			r.Body = &cardDAVReportBody{Reader: bytes.NewReader(body), Closer: r.Body}
			if err == nil && report.XMLName.Space == "urn:ietf:params:xml:ns:carddav" &&
				(report.XMLName.Local == "addressbook-query" || report.XMLName.Local == "addressbook-multiget") {
				r = r.WithContext(context.WithValue(r.Context(), cardDAVReportDataRequestedKey{}, report.Prop.AddressData != nil))
			}
		}
		handler.ServeHTTP(w, r)
	})
}

type cardDAVReportBody struct {
	io.Reader
	io.Closer
}
