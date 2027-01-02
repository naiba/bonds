package services

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
)

type davResourceClient struct {
	*carddav.Client
	origin   string
	endpoint *url.URL
}

type davRequestTargetKey struct{}

type davRequestTarget struct {
	href string
	url  *url.URL
}

// A relative path in a stored mapping has a decoded last component.
// If it contains an embedded slash the only lossless spelling is absolute.
func davObjectPath(u *url.URL) (string, bool) {
	path := u.EscapedPath()
	start := strings.LastIndexByte(path, '/') + 1
	name, _ := url.PathUnescape(path[start:])
	if strings.Contains(name, "/") || u.RawQuery != "" || u.ForceQuery {
		return "", false
	}
	return path[:start] + name, true
}

// Compare both sides, including previously stored mixed-case escapes. A local
// mapping already holds a decoded filename, so only normalize its collection.
// Leave the original href intact for requests and conditional database writes.
func davResourceKey(origin, href string) string {
	local := href
	if !strings.HasPrefix(href, "/") || strings.HasPrefix(href, "//") {
		u, err := url.Parse(href)
		if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || davSubscriptionHost(href) != origin {
			return href
		}
		var ok bool
		local, ok = davObjectPath(u)
		if !ok {
			u.RawPath = davEscapedPath(u)
			return origin + u.RequestURI()
		}
		if !strings.HasPrefix(local, "/") || strings.HasPrefix(local, "//") {
			return href
		}
	}
	start := strings.LastIndexByte(local, '/') + 1
	return davCollectionPrefix(local[:start]) + local[start:]
}

// The transport has already rewritten hrefs for the client's one decoding
// step. Distinct wire spellings can now identify the same update or deletion.
func recordDavResponsePath(seen map[string]bool, origin, href string) bool {
	u, err := url.Parse(href)
	if err != nil || u.Path == "" {
		return false
	}
	key := davResourceKey(origin, u.Path)
	if seen[key] {
		return false
	}
	seen[key] = true
	return true
}

// go-webdav exposes URL.Path only. Preserve the escaped collection before
// that conversion erases the distinction between %2F, %252F and a slash.
func davResponseHref(origin, href string, object bool) (string, error) {
	u, err := url.Parse(href)
	if err != nil || u.Path == "" {
		return "", errDavRevisionIncomplete
	}
	if (u.IsAbs() || u.Host != "") && (u.User != nil || davSubscriptionHost(href) != origin) {
		return "", errDavObjectChanged
	}
	path := u.RequestURI()
	if object {
		if local, ok := davObjectPath(u); ok {
			path = local
		} else {
			path = origin + path
		}
	}
	if path == u.Path {
		return href, nil
	}
	// The library decodes this string once, both in XML and in Location.
	return strings.ReplaceAll(url.PathEscape(path), ":", "%3A"), nil
}

// Empty PROPFIND targets are resolved with path.Join on the decoded
// endpoint by go-webdav, before the principal or home set is known.
func (c davResourceClient) discoveryContext(ctx context.Context) context.Context {
	if c.endpoint.RawPath != "" || c.endpoint.RawQuery != "" || strings.Contains(c.endpoint.Path, "%") {
		return context.WithValue(ctx, davRequestTargetKey{}, davRequestTarget{path.Clean(c.endpoint.Path), c.endpoint})
	}
	return ctx
}

func (c davResourceClient) FindCurrentUserPrincipal(ctx context.Context) (string, error) {
	return c.Client.FindCurrentUserPrincipal(c.discoveryContext(ctx))
}

func (c davResourceClient) FindAddressBookHomeSet(ctx context.Context, principal string) (string, error) {
	if principal == "" {
		ctx = c.discoveryContext(ctx)
	}
	ctx, path, err := c.requestPath(ctx, principal, false)
	if err != nil {
		return "", err
	}
	return c.Client.FindAddressBookHomeSet(ctx, path)
}

func (c davResourceClient) FindAddressBooks(ctx context.Context, home string) ([]carddav.AddressBook, error) {
	ctx, path, err := c.requestPath(ctx, home, false)
	if err != nil {
		return nil, err
	}
	return c.Client.FindAddressBooks(ctx, path)
}

// A push-only book can use the endpoint itself as the collection. go-webdav
// joins anything without a leading slash to that endpoint, including a full
// URL. Resolve same-origin hrefs before both the write and its recovery.
func (c davResourceClient) requestPath(ctx context.Context, href string, object bool) (context.Context, string, error) {
	if !strings.Contains(href, "://") && !strings.HasPrefix(href, "//") && !strings.ContainsAny(href, "%?") {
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
	// Older discovery results can already contain an unescaped percent sign.
	// Treat such a local path as decoded, never repair an absolute authority.
	var invalidEscape url.EscapeError
	if errors.As(err, &invalidEscape) && strings.HasPrefix(href, "/") && !strings.HasPrefix(href, "//") {
		u, err = &url.URL{Path: href}, nil
	}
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
			u.RawPath = u.EscapedPath() + (&url.URL{Path: name}).EscapedPath()
			u.Path += name
		}
		// The library accepts only URL.Path. Preserve escaped separators
		// on the wire and in the path used to verify the receipt.
		ctx = context.WithValue(ctx, davRequestTargetKey{}, davRequestTarget{path, u})
	}
	return ctx, path, nil
}

// When Location is omitted, the library echoes the path argument. Keep
// the original URI if converting to a relative mapping would change its name.
func preserveDavObjectURI(href, path string, obj *carddav.AddressObject) {
	if obj != nil && obj.Path == path && href != path {
		if u, err := url.Parse(href); err == nil && u.IsAbs() {
			obj.Path = href
		}
	}
}

func (c davResourceClient) PutAddressObject(ctx context.Context, href string, card vcard.Card) (*carddav.AddressObject, error) {
	ctx, path, err := c.requestPath(ctx, href, true)
	if err != nil {
		return nil, err
	}
	obj, err := c.Client.PutAddressObject(ctx, path, card)
	preserveDavObjectURI(href, path, obj)
	return obj, err
}

func (c davResourceClient) GetAddressObject(ctx context.Context, href string) (*carddav.AddressObject, error) {
	ctx, path, err := c.requestPath(ctx, href, true)
	if err != nil {
		return nil, err
	}
	obj, err := c.Client.GetAddressObject(ctx, path)
	preserveDavObjectURI(href, path, obj)
	return obj, err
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
type davMultiGetPaths struct{}
type davSyncReport struct{}
type davSyncError struct {
	XMLName    xml.Name
	Text       string            `xml:",chardata"`
	Conditions []davPropertyText `xml:",any"`
}

func (e davSyncError) isLimit() bool {
	if e.XMLName.Space != "DAV:" || strings.TrimSpace(e.Text) != "" || len(e.Conditions) != 1 {
		return false
	}
	field := e.Conditions[0]
	return field.XMLName == (xml.Name{Space: "DAV:", Local: "number-of-matches-within-limits"}) &&
		len(field.Children) == 0 && strings.TrimSpace(field.Text) == ""
}

type davSyncPage struct {
	marker int // one-based DAV:response position, zero for the final page
}

var errDavSyncContinuation = errors.New("incomplete CardDAV sync continuation")

func (c davResourceClient) SyncCollection(ctx context.Context, book string, query *carddav.SyncQuery) (*carddav.SyncResponse, error) {
	ctx, book, err := c.requestPath(ctx, book, false)
	if err != nil {
		return nil, err
	}
	// A rename and its deletion may land on different pages. Submit only
	// the complete listing to the existing snapshot and ownership checks.
	next := *query
	seen := map[string]bool{next.SyncToken: true}
	var order []string
	var latest map[string]carddav.AddressObject
	for {
		page := new(davSyncPage)
		result, err := c.Client.SyncCollection(context.WithValue(ctx, davSyncReport{}, page), book, &next)
		if latest == nil && page.marker == 0 {
			return result, err
		}
		if err != nil || !completeDavSyncListing(result) || seen[result.SyncToken] {
			// Even an expired *intermediate* token says nothing about
			// the stored checkpoint. Retry from the original token.
			return nil, errDavSyncContinuation
		}
		if latest == nil {
			latest = make(map[string]carddav.AddressObject)
		}
		// The same href can change again between reports. Within one
		// report duplicates remain ambiguous and are rejected below.
		remember := func(obj carddav.AddressObject) {
			key := davResourceKey(c.origin, obj.Path)
			if _, ok := latest[key]; !ok {
				order = append(order, key)
			}
			latest[key] = obj
		}
		for _, obj := range result.Updated {
			remember(obj)
		}
		for _, path := range result.Deleted {
			remember(carddav.AddressObject{Path: path})
		}
		if page.marker == 0 {
			listing := &carddav.SyncResponse{SyncToken: result.SyncToken}
			for _, key := range order {
				obj := latest[key]
				if obj.ETag == "" {
					listing.Deleted = append(listing.Deleted, obj.Path)
				} else {
					listing.Updated = append(listing.Updated, obj)
				}
			}
			return listing, nil
		}
		seen[result.SyncToken] = true
		next.SyncToken = result.SyncToken
	}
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
func checkDavSyncReport(body []byte, origin, collection string, page *davSyncPage) error {
	var report struct {
		XMLName   xml.Name          `xml:"DAV: multistatus"`
		Text      string            `xml:",chardata"`
		Tokens    []davPropertyText `xml:"sync-token"`
		Errors    []struct{}        `xml:"DAV: error"`
		Responses []struct {
			Errors []davSyncError    `xml:"error"`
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
	for index, item := range report.Responses {
		if strings.TrimSpace(item.Text) != "" || !singleDavSyncField(item.Href) ||
			len(item.Status) > 0 && (!validDavSyncStatus(item.Status) || len(item.Props) != 0) {
			return errDavRevisionIncomplete
		}
		// The client reduces hrefs to their path. Conflicting entries
		// would be applied as an update followed by a deletion.
		if !recordDavResponsePath(seen, origin, item.Href[0].Text) {
			return errDavRevisionIncomplete
		}
		// RFC 6578 section 3.6 uses a 507 for the requested collection only.
		// A failed child, quota error or second marker is not pagination.
		if len(item.Status) > 0 && strings.SplitN(item.Status[0].Text, " ", 3)[1] == "507" {
			u, err := url.Parse(item.Href[0].Text)
			if err != nil || page.marker != 0 || len(item.Errors) > 1 ||
				strings.TrimSuffix(davResourceKey(origin, u.Path), "/") != strings.TrimSuffix(davResourceKey(origin, collection), "/") {
				return errDavRevisionIncomplete
			}
			if len(item.Errors) == 1 && !item.Errors[0].isLimit() {
				return errDavRevisionIncomplete
			}
			page.marker = index + 1
			continue
		}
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

// go-webdav treats every non-404 error as fatal. Remove just the validated
// collection marker, leaving the library to decode the unmodified resources.
func withoutDavSyncMarker(body []byte, marker int) ([]byte, error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	root := false
	for {
		start := d.InputOffset()
		token, err := d.Token()
		if err != nil {
			return nil, errDavRevisionIncomplete
		}
		elem, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if !root {
			root = true
			continue
		}
		if d.Skip() != nil {
			return nil, errDavRevisionIncomplete
		}
		if elem.Name == (xml.Name{Space: "DAV:", Local: "response"}) {
			marker--
			if marker == 0 {
				return append(body[:start], body[d.InputOffset():]...), nil
			}
		}
	}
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
	// MultiGet marshals each href as a decoded Path. Restore the actual
	// wire URI in the request body just as for individual requests.
	targets := make([]string, 0, len(query.Paths))
	for _, href := range query.Paths {
		target, path, err := c.requestPath(ctx, href, true)
		if err != nil {
			return nil, err
		}
		if wire, ok := target.Value(davRequestTargetKey{}).(davRequestTarget); ok && wire.href == path {
			targets = append(targets, wire.url.RequestURI())
		} else {
			targets = append(targets, (&url.URL{Path: path}).EscapedPath())
		}
	}
	if len(targets) > 0 {
		ctx = context.WithValue(ctx, davMultiGetPaths{}, targets)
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
func checkDavAddressReport(body []byte, origin string) error {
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
		if !recordDavResponsePath(seen, origin, r.Href[0].Text) {
			return errDavRevisionIncomplete
		}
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
