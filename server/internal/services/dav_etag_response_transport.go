package services

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"

	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

type davETagCompatibilityTransport struct {
	base   http.RoundTripper
	origin string
}

func (t *davETagCompatibilityTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport := t.base
	if transport == nil {
		transport = http.DefaultTransport
	}

	// go-webdav exposes no conditional headers on PUT or DELETE. Apply
	// them to this request only, including authentication retries.
	condition, _ := request.Context().Value(davConditionKey{}).(*davWriteCondition)
	write := request.Method == http.MethodPut || request.Method == http.MethodDelete
	if condition != nil && write {
		request = request.Clone(request.Context())
		if request.Method == http.MethodPut && condition.source != "" {
			request.Header.Set(DavPublicationHeader, condition.source)
		}
		if condition.etag == "" {
			if request.Method != http.MethodPut {
				return nil, errDavObjectChanged
			}
			request.Header.Set("If-None-Match", "*")
		} else {
			request.Header.Set("If-Match", strconv.Quote(condition.etag))
		}
		// A failed write may have no HTTP response. Do not mistake a
		// preceding lookup's 404 for a rejection of the PUT itself.
		condition.status = 0
		condition.cardRejected = false
		condition.sent = true
	}
	// go-webdav puts the entire href in Path, escaping '%' a second
	// time. Apply only the path and query, never a different authority.
	wire := request
	if target, ok := request.Context().Value(davRequestTargetKey{}).(davRequestTarget); ok && request.URL.Path == target.href {
		wire = request.Clone(request.Context())
		wire.URL.Path, wire.URL.RawPath = target.url.Path, target.url.RawPath
		wire.URL.RawQuery, wire.URL.ForceQuery = target.url.RawQuery, target.url.ForceQuery
	}
	if paths, ok := request.Context().Value(davMultiGetPaths{}).([]string); ok && request.Method == "REPORT" {
		body, err := io.ReadAll(request.Body)
		request.Body.Close()
		if err != nil {
			return nil, err
		}
		body, err = normalizeDAVXML(body, func(_ string) (string, error) {
			if len(paths) == 0 {
				return "", errDavRevisionIncomplete
			}
			path := paths[0]
			paths = paths[1:]
			return path, nil
		})
		if err != nil || len(paths) != 0 {
			return nil, errDavRevisionIncomplete
		}
		wire = wire.Clone(request.Context())
		wire.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		wire.Body, _ = wire.GetBody()
		wire.ContentLength = int64(len(body))
	}
	response, err := transport.RoundTrip(wire)
	if wire != request && response != nil {
		// GetAddressObject reads Request.URL.Path as the resource identity.
		response.Request = request
	}
	if condition != nil && response != nil && (!condition.sent || write) {
		condition.status = response.StatusCode
	}
	if err != nil || response == nil || response.Body == nil {
		return response, err
	}

	success := response.StatusCode >= 200 && response.StatusCode < 300
	if loc := response.Header.Get("Location"); t.origin != "" && success && loc != "" && (request.Method == http.MethodGet || request.Method == http.MethodPut) {
		href, err := davResponseHref(t.origin, loc, true)
		if err != nil {
			response.Body.Close()
			return nil, err
		}
		response.Header.Set("Location", href)
	}
	discovery := success && request.Method == "PROPFIND" && t.origin != ""
	get := success && request.Method == http.MethodGet && request.Header.Get("Accept") == "text/vcard"
	report, _ := request.Context().Value(davAddressReport{}).(bool)
	report = report && success && request.Method == "REPORT"
	page, _ := request.Context().Value(davSyncReport{}).(*davSyncPage)
	syncReport := page != nil && request.Method == "REPORT"
	if syncReport && (response.Header.Get("Content-Range") != "" || success && response.StatusCode != http.StatusMultiStatus) {
		response.Body.Close()
		return nil, errDavRevisionIncomplete
	}
	if !discovery && !get && !report && !(syncReport && success) && !isXMLContentType(response.Header.Get("Content-Type")) {
		return response, nil
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if (get || report) && (readErr != nil || closeErr != nil) {
		return nil, errDavRevisionIncomplete
	}
	if get {
		if err := checkDavAddressObject(response, body); err != nil {
			return nil, err
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
		return response, nil
	}
	if readErr != nil {
		return nil, fmt.Errorf("read DAV XML response body: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close DAV XML response body: %w", closeErr)
	}

	// Authentication negotiation takes place inside the base transport.
	// Only the final PUT can reject this card. A conflict href never
	// supplies a path or a version for another write.
	if condition != nil && request.Method == http.MethodPut {
		condition.cardRejected = rejectsDavCard(response.StatusCode, response.Header.Get("Content-Type"), body)
	}
	var href func(string) (string, error)
	if t.origin != "" && (discovery || report || syncReport && success) {
		href = func(text string) (string, error) { return davResponseHref(t.origin, text, !discovery) }
	}
	normalizedBody, err := normalizeDAVXML(body, href)
	if err != nil {
		return nil, err
	}
	if syncReport {
		if response.StatusCode == http.StatusForbidden && hasDavPrecondition(response.Header.Get("Content-Type"), body, func(name xml.Name) bool {
			return name.Space == "DAV:" && name.Local == "valid-sync-token"
		}) {
			return nil, errDavSyncTokenExpired
		}
		if success {
			target, err := davResponseHref(t.origin, wire.URL.RequestURI(), true)
			if err != nil {
				return nil, err
			}
			collection, err := url.Parse(target)
			if err != nil {
				return nil, err
			}
			if err := checkDavSyncReport(normalizedBody, t.origin, collection.Path, page); err != nil {
				return nil, err
			}
			if page.marker != 0 {
				normalizedBody, err = withoutDavSyncMarker(normalizedBody, page.marker)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if report {
		if response.StatusCode != http.StatusMultiStatus || response.Header.Get("Content-Range") != "" {
			return nil, errDavRevisionIncomplete
		}
		if err := checkDavAddressReport(normalizedBody, t.origin); err != nil {
			return nil, err
		}
		if peer, ok := request.Context().Value(davPeerReportKey{}).(*davPeerReport); ok {
			*peer = davPeerReport{stableID: response.Header.Get(DavPublicationHeader) == DavStableContactID}
			peer.visible = strings.Split(response.Header.Get(DavVisiblePropertiesHeader), ",")
			for _, key := range strings.Split(response.Header.Get(DavVisibleDatesHeader), ",") {
				switch strings.TrimSpace(key) {
				case "BDAY":
					peer.birthday = true
				case "ANNIVERSARY":
					peer.anniversary = true
				}
			}
		}
	}
	response.Body = io.NopCloser(bytes.NewReader(normalizedBody))
	if !bytes.Equal(body, normalizedBody) {
		response.ContentLength = int64(len(normalizedBody))
		response.Header.Set("Content-Length", fmt.Sprintf("%d", len(normalizedBody)))
	}

	return response, nil
}

// A plain 403 or 409 can be temporary. Require a complete DAV:error document
// with a CardDAV precondition as a direct child, not text in a diagnostic.
func rejectsDavCard(status int, contentType string, body []byte) bool {
	if status != http.StatusForbidden && status != http.StatusConflict {
		return false
	}
	return hasDavPrecondition(contentType, body, func(name xml.Name) bool {
		if name.Space == "urn:ietf:params:xml:ns:carddav" {
			switch name.Local {
			case "no-uid-conflict", "supported-address-data", "valid-address-data", "valid-address-object-resource", "max-resource-size":
				return true
			}
		}
		return false
	})
}

func hasDavPrecondition(contentType string, body []byte, match func(xml.Name) bool) bool {
	_, params, err := mime.ParseMediaType(contentType)
	charset := strings.ToLower(params["charset"])
	body, encoding, signed := davXMLText(body, charset)
	if err != nil || encoding == "" {
		return false
	}
	// Only strip a matching XML declaration from the decoded view. Letting
	// the decoder apply its encoding again would corrupt UTF-16 responses.
	var declared string
	if match := davXMLDeclaration.FindSubmatch(body); match != nil {
		declared = strings.ToLower(string(match[1]) + string(match[2]))
		if !matchesDavEncoding(encoding, declared) || declared == "utf-16" && !signed {
			return false
		}
		body = body[len(match[0]):]
	}
	if !signed && charset == "" && encoding != "utf-8" && declared != encoding {
		return false
	}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	depth := 0
	root, rejected := false, false
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return rejected && depth == 0
		}
		if err != nil {
			return false
		}
		switch item := token.(type) {
		case xml.ProcInst:
			if strings.EqualFold(item.Target, "xml") {
				return false
			}
		case xml.StartElement:
			if depth == 0 {
				if root || item.Name.Space != "DAV:" || item.Name.Local != "error" {
					return false
				}
				root = true
			}
			if depth == 1 && match(item.Name) {
				rejected = true
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.Trim(item, " \t\r\n")) != 0 {
				return false
			}
		}
	}
}

var davXMLDeclaration = regexp.MustCompile(`^<\?xml\s+version\s*=\s*(?:"1\.0"|'1\.0')(?:\s+encoding\s*=\s*(?:"([a-zA-Z][a-zA-Z0-9._-]*)"|'([a-zA-Z][a-zA-Z0-9._-]*)'))?(?:\s+standalone\s*=\s*(?:"(?:yes|no)"|'(?:yes|no)'))?\s*\?>`)

func matchesDavEncoding(actual, declared string) bool {
	return declared == "" || actual == declared || declared == "utf-16" && strings.HasPrefix(actual, "utf-16")
}

// XML processors must accept UTF-8 and UTF-16. A generic UTF-16 label
// requires a signature. An explicit byte order can also come from MIME.
// Never repair conflicting or truncated evidence into a terminal refusal.
func davXMLText(data []byte, charset string) ([]byte, string, bool) {
	signed := false
	encoding := "utf-8"
	switch {
	case bytes.HasPrefix(data, []byte("\xff\xfe")):
		data, signed, encoding = data[2:], true, "utf-16le"
	case bytes.HasPrefix(data, []byte("\xfe\xff")):
		data, signed, encoding = data[2:], true, "utf-16be"
	case charset == "utf-16le" || charset == "utf-16be":
		encoding = charset
	case charset == "" && bytes.HasPrefix(data, []byte("<\x00?\x00")):
		encoding = "utf-16le"
	case charset == "" && bytes.HasPrefix(data, []byte("\x00<\x00?")):
		encoding = "utf-16be"
	}
	if !matchesDavEncoding(encoding, charset) {
		return nil, "", false
	}
	if encoding == "utf-8" {
		return bytes.TrimPrefix(data, []byte("\uFEFF")), encoding, false
	}
	if len(data)%2 != 0 {
		return nil, "", false
	}
	var order binary.ByteOrder = binary.BigEndian
	if encoding == "utf-16le" {
		order = binary.LittleEndian
	}
	var text bytes.Buffer
	for len(data) > 0 {
		r := rune(order.Uint16(data))
		data = data[2:]
		if utf16.IsSurrogate(r) {
			if len(data) == 0 {
				return nil, "", false
			}
			r = utf16.DecodeRune(r, rune(order.Uint16(data)))
			if r == unicode.ReplacementChar {
				return nil, "", false
			}
			data = data[2:]
		}
		text.WriteRune(r)
	}
	return text.Bytes(), encoding, signed
}

func isXMLContentType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	return mediaType == "application/xml" || mediaType == "text/xml" || strings.HasSuffix(mediaType, "+xml")
}

// Only replace DAV text nodes consumed by the client. Re-encoding the full
// XML tree can change unrelated extension properties or vCard payloads.
func normalizeDAVXML(body []byte, href func(string) (string, error)) ([]byte, error) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	var normalized bytes.Buffer
	var lastEnd int64
	var parents []xml.Name
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if href != nil {
				return nil, errDavRevisionIncomplete
			}
			return body, nil
		}
		switch item := token.(type) {
		case xml.StartElement:
			var parent string
			if len(parents) > 0 {
				parent = parents[len(parents)-1].Local
			}
			address := href != nil && item.Name.Local == "href" && (parent == "response" || parent == "addressbook-home-set" || parent == "current-user-principal" || parent == "addressbook-multiget")
			if item.Name.Space != "DAV:" || (!address && item.Name.Local != "getetag") {
				parents = append(parents, item.Name)
				continue
			}
			start := decoder.InputOffset()
			var value davPropertyText
			if decoder.DecodeElement(&value, &item) != nil {
				if href != nil {
					return nil, errDavRevisionIncomplete
				}
				return body, nil
			}
			end := int64(bytes.LastIndex(body[:decoder.InputOffset()], []byte("</")))
			if end < start || len(value.Children) != 0 {
				if address {
					return nil, errDavRevisionIncomplete
				}
				continue
			}
			text := value.Text
			if address {
				changed, err := href(text)
				if err != nil {
					return nil, err
				}
				if changed == text {
					continue
				}
				normalized.Write(body[lastEnd:start])
				if err := xml.EscapeText(&normalized, []byte(changed)); err != nil {
					return nil, err
				}
			} else {
				if string(body[start:end]) != text || !isBareDAVETag(text) {
					continue
				}
				// go-webdav passes this exact text to strconv.Unquote.
				normalized.Write(body[lastEnd:start])
				normalized.WriteString(`"` + text + `"`)
			}
			lastEnd = end
		case xml.EndElement:
			parents = parents[:len(parents)-1]
		}
	}
	if lastEnd == 0 {
		return body, nil
	}
	normalized.Write(body[lastEnd:])
	return normalized.Bytes(), nil
}

func isBareDAVETag(value string) bool {
	return value != "" && !strings.HasPrefix(value, "W/") && !strings.ContainsRune(value, '"') && !strings.ContainsRune(value, '\\') && !strings.ContainsFunc(value, unicode.IsSpace)
}

var _ http.RoundTripper = (*davETagCompatibilityTransport)(nil)
