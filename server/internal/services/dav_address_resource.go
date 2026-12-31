package services

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
)

type davResourceClient struct {
	*carddav.Client
	origin string
}

type davRequestTargetKey struct{}

type davRequestTarget struct {
	href string
	url  *url.URL
}

// A push-only book can use the endpoint itself as the collection. go-webdav
// joins anything without a leading slash to that endpoint, including a full
// URL. Resolve same-origin hrefs before both the write and its recovery.
func (c davResourceClient) requestPath(ctx context.Context, href string, object bool) (context.Context, string, error) {
	if !strings.Contains(href, "://") && !strings.HasPrefix(href, "//") && !strings.Contains(href, "%") {
		return ctx, href, nil
	}
	// REPORT returns decoded object names. A literal '%' in a filename
	// is data, even if the configured collection contains URL escapes.
	var name string
	if object && strings.HasPrefix(href, "/") && !strings.HasPrefix(href, "//") {
		start := strings.LastIndexByte(href, '/') + 1
		href, name = href[:start], href[start:]
		if !strings.Contains(href, "%") {
			return ctx, href + name, nil
		}
	}
	u, err := url.Parse(href)
	if err != nil {
		return nil, "", err
	}
	if u.IsAbs() || u.Host != "" {
		if u.User != nil || davSubscriptionHost(href) != c.origin {
			return nil, "", errDavObjectChanged
		}
		if u.Path == "" {
			u.Path = "/"
		}
	}
	if !strings.HasPrefix(u.Path, "/") {
		return ctx, href, nil
	}
	path := u.RequestURI() + name
	if path != u.Path+name {
		if name != "" {
			u.RawPath = u.EscapedPath() + url.PathEscape(name)
			u.Path += name
		}
		// The library accepts only URL.Path. Preserve escaped separators
		// on the wire and in the path used to verify the receipt.
		ctx = context.WithValue(ctx, davRequestTargetKey{}, davRequestTarget{path, u})
	}
	return ctx, path, nil
}

func (c davResourceClient) PutAddressObject(ctx context.Context, href string, card vcard.Card) (*carddav.AddressObject, error) {
	ctx, path, err := c.requestPath(ctx, href, true)
	if err != nil {
		return nil, err
	}
	return c.Client.PutAddressObject(ctx, path, card)
}

func (c davResourceClient) GetAddressObject(ctx context.Context, href string) (*carddav.AddressObject, error) {
	ctx, path, err := c.requestPath(ctx, href, true)
	if err != nil {
		return nil, err
	}
	return c.Client.GetAddressObject(ctx, path)
}

func (c davResourceClient) RemoveAll(ctx context.Context, href string) error {
	ctx, path, err := c.requestPath(ctx, href, true)
	if err != nil {
		return err
	}
	return c.Client.RemoveAll(ctx, path)
}

// Only query and multiget REPORTs carry complete cards. SyncCollection
// returns paths and versions and must not be treated as an empty book.
type davAddressReport struct{}
type davSyncReport struct{}

func (c davResourceClient) SyncCollection(ctx context.Context, book string, query *carddav.SyncQuery) (*carddav.SyncResponse, error) {
	ctx, book, err := c.requestPath(ctx, book, false)
	if err != nil {
		return nil, err
	}
	// An incomplete initial listing also makes a missing path look removed.
	ctx = context.WithValue(ctx, davSyncReport{}, true)
	return c.Client.SyncCollection(ctx, book, query)
}

// go-webdav reads these elements by local name, so a namespaced extension
// can otherwise override the DAV value after validation.
func singleDavSyncField(values []davPropertyText) bool {
	return singleDavText(values) && values[0].XMLName.Space == "DAV:"
}

func validDavSyncStatus(status []davPropertyText) bool {
	if !singleDavSyncField(status) {
		return false
	}
	// The client treats any three words with 404 in the middle as deletion.
	parts := strings.SplitN(status[0].Text, " ", 3)
	if len(parts) != 3 || len(parts[1]) != 3 {
		return false
	}
	_, _, ok := http.ParseHTTPVersion(parts[0])
	return ok || parts[0] == "HTTP/2" || parts[0] == "HTTP/3"
}

// A truncated or ambiguous listing cannot authorize a deletion. The library
// otherwise accepts the first XML document and the last token or status.
func checkDavSyncReport(body []byte) error {
	var report struct {
		XMLName   xml.Name          `xml:"DAV: multistatus"`
		Text      string            `xml:",chardata"`
		Tokens    []davPropertyText `xml:"sync-token"`
		Errors    []struct{}        `xml:"DAV: error"`
		Responses []struct {
			Text   string            `xml:",chardata"`
			Href   []davPropertyText `xml:"href"`
			Status []davPropertyText `xml:"status"`
			Props  []struct {
				Status []davPropertyText `xml:"status"`
				Values []struct {
					Tags []davPropertyText `xml:"getetag"`
				} `xml:"DAV: prop"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	if decoder.Decode(&report) != nil || len(bytes.TrimSpace(body[decoder.InputOffset():])) != 0 ||
		strings.TrimSpace(report.Text) != "" || len(report.Errors) != 0 || !singleDavSyncField(report.Tokens) {
		return errDavRevisionIncomplete
	}
	seen := make(map[string]bool, len(report.Responses))
	for _, item := range report.Responses {
		if strings.TrimSpace(item.Text) != "" || !singleDavSyncField(item.Href) ||
			len(item.Status) > 0 && (!validDavSyncStatus(item.Status) || len(item.Props) != 0) {
			return errDavRevisionIncomplete
		}
		// The client reduces hrefs to their path. Conflicting entries
		// would be applied as an update followed by a deletion.
		href, err := url.Parse(item.Href[0].Text)
		if err != nil || href.Path == "" || seen[href.Path] {
			return errDavRevisionIncomplete
		}
		seen[href.Path] = true
		// DecodeProp uses the first version. A second one could describe
		// another revision, even if the first happens to match the read.
		var tags []davPropertyText
		for _, prop := range item.Props {
			if len(prop.Values) != 1 || !validDavSyncStatus(prop.Status) {
				return errDavRevisionIncomplete
			}
			if len(prop.Values[0].Tags) > 0 {
				if strings.SplitN(prop.Status[0].Text, " ", 3)[1] != "200" {
					return errDavRevisionIncomplete
				}
				tags = append(tags, prop.Values[0].Tags...)
			}
		}
		if len(tags) > 0 && (!singleDavSyncField(tags) || !validDavResourceTag(tags[0].Text)) {
			return errDavRevisionIncomplete
		}
	}
	return nil
}

func (c davResourceClient) QueryAddressBook(ctx context.Context, book string, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
	ctx, book, err := c.requestPath(ctx, book, false)
	if err != nil {
		return nil, err
	}
	return c.Client.QueryAddressBook(context.WithValue(ctx, davAddressReport{}, true), book, query)
}

func (c davResourceClient) MultiGetAddressBook(ctx context.Context, book string, query *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
	ctx, book, err := c.requestPath(ctx, book, false)
	if err != nil {
		return nil, err
	}
	return c.Client.MultiGetAddressBook(context.WithValue(ctx, davAddressReport{}, true), book, query)
}

// The client only decodes the first card, but an If-Match update or delete
// affects the entire resource. A second complete card is independent content.
// A truncated response proves neither ownership nor absence.
func checkDavAddressData(data []byte) error {
	dec := vcard.NewDecoder(bytes.NewReader(data))
	if _, err := dec.Decode(); err != nil {
		return errDavRevisionIncomplete
	}
	switch _, err := dec.Decode(); err {
	case io.EOF:
		return nil
	case nil:
		return errDavIndependentRevision
	default:
		return errDavRevisionIncomplete
	}
}

func validDavResourceTag(tag string) bool {
	return len(tag) > 2 && tag[0] == '"' && tag[len(tag)-1] == '"' && strongDavRevision(tag[1:len(tag)-1])
}

func checkDavAddressObject(response *http.Response, body []byte) error {
	tags := response.Header.Values("ETag")
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Range") != "" || len(tags) != 1 || !validDavResourceTag(tags[0]) {
		return errDavRevisionIncomplete
	}
	return checkDavAddressData(body)
}

type davPropertyText struct {
	XMLName  xml.Name
	Text     string     `xml:",chardata"`
	Children []struct{} `xml:",any"`
}

func singleDavText(values []davPropertyText) bool {
	return len(values) == 1 && len(values[0].Children) == 0 && values[0].Text != ""
}

// Validate the association before go-webdav selects the first matching
// property. Never combine the version of one response with another card.
func checkDavAddressReport(body []byte) error {
	var report struct {
		Text      string     `xml:",chardata"`
		Errors    []struct{} `xml:"DAV: error"`
		XMLName   xml.Name   `xml:"DAV: multistatus"`
		Responses []struct {
			Href   []davPropertyText `xml:"DAV: href"`
			Status []string          `xml:"DAV: status"`
			Props  []struct {
				Status []string `xml:"DAV: status"`
				Values []struct {
					Tags  []davPropertyText `xml:"DAV: getetag"`
					Cards []davPropertyText `xml:"urn:ietf:params:xml:ns:carddav address-data"`
				} `xml:"DAV: prop"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	if decoder.Decode(&report) != nil || len(report.Errors) > 0 || strings.TrimSpace(report.Text) != "" || len(bytes.TrimSpace(body[decoder.InputOffset():])) != 0 {
		return errDavRevisionIncomplete
	}
	seen := make(map[string]bool, len(report.Responses))
	for _, r := range report.Responses {
		if !singleDavText(r.Href) || len(r.Status) > 0 {
			return errDavRevisionIncomplete
		}
		href, err := url.Parse(r.Href[0].Text)
		if err != nil || href.Path == "" || seen[href.Path] {
			return errDavRevisionIncomplete
		}
		seen[href.Path] = true
		var tags, cards []davPropertyText
		for _, prop := range r.Props {
			if len(prop.Values) != 1 || len(prop.Status) != 1 {
				return errDavRevisionIncomplete
			}
			values := prop.Values[0]
			if len(values.Tags)+len(values.Cards) == 0 {
				continue
			}
			fields := strings.Fields(prop.Status[0])
			if len(fields) < 2 || fields[1] != "200" {
				return errDavRevisionIncomplete
			}
			tags = append(tags, values.Tags...)
			cards = append(cards, values.Cards...)
		}
		if !singleDavText(tags) || !validDavResourceTag(tags[0].Text) || !singleDavText(cards) {
			return errDavRevisionIncomplete
		}
		if err := checkDavAddressData([]byte(cards[0].Text)); err != nil {
			return err
		}
	}
	return nil
}
