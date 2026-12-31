package services

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"net/http"

	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

type davETagCompatibilityTransport struct {
	base http.RoundTripper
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
	get := success && request.Method == http.MethodGet && request.Header.Get("Accept") == "text/vcard"
	report, _ := request.Context().Value(davAddressReport{}).(bool)
	report = report && success && request.Method == "REPORT"
	syncReport, _ := request.Context().Value(davSyncReport{}).(bool)
	syncReport = syncReport && request.Method == "REPORT"
	if syncReport && (response.Header.Get("Content-Range") != "" || success && response.StatusCode != http.StatusMultiStatus) {
		response.Body.Close()
		return nil, errDavRevisionIncomplete
	}
	if !get && !report && !(syncReport && success) && !isXMLContentType(response.Header.Get("Content-Type")) {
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
	normalizedBody := normalizeDAVETags(body)
	if syncReport {
		if response.StatusCode == http.StatusForbidden && hasDavPrecondition(response.Header.Get("Content-Type"), body, func(name xml.Name) bool {
			return name.Space == "DAV:" && name.Local == "valid-sync-token"
		}) {
			return nil, errDavSyncTokenExpired
		}
		if success {
			if err := checkDavSyncReport(normalizedBody); err != nil {
				return nil, err
			}
		}
	}
	if report {
		if response.StatusCode != http.StatusMultiStatus || response.Header.Get("Content-Range") != "" {
			return nil, errDavRevisionIncomplete
		}
		if err := checkDavAddressReport(normalizedBody); err != nil {
			return nil, err
		}
		if peer, ok := request.Context().Value(davPeerReportKey{}).(*bool); ok {
			*peer = response.Header.Get(DavPublicationHeader) == DavStableContactID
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

func normalizeDAVETags(body []byte) []byte {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	var replacements []davETagTextReplacement
	var element *davETagElement

	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return body
		}

		switch token := token.(type) {
		case xml.StartElement:
			if element == nil && token.Name.Space == "DAV:" && token.Name.Local == "getetag" {
				element = &davETagElement{contentStart: decoder.InputOffset()}
			} else if element != nil {
				element.hasNestedContent = true
			}
		case xml.CharData:
			if element != nil {
				element.text.Write([]byte(token))
			}
		case xml.EndElement:
			if element != nil && token.Name.Space == "DAV:" && token.Name.Local == "getetag" {
				contentEnd := bytes.LastIndex(body[:decoder.InputOffset()], []byte("</"))
				text := element.text.String()
				if int64(contentEnd) >= element.contentStart && !element.hasNestedContent {
					rawText := body[element.contentStart:int64(contentEnd)]
					if string(rawText) == text && isBareDAVETag(text) {
						// Some DAV servers omit ETag quotes, but go-webdav passes this exact text to strconv.Unquote.
						replacements = append(replacements, davETagTextReplacement{
							start: element.contentStart,
							end:   int64(contentEnd),
							value: []byte(`"` + string(rawText) + `"`),
						})
					}
				}
				element = nil
			}
		}
	}

	if len(replacements) == 0 {
		return body
	}

	var normalized bytes.Buffer
	lastEnd := int64(0)
	for _, replacement := range replacements {
		normalized.Write(body[lastEnd:replacement.start])
		normalized.Write(replacement.value)
		lastEnd = replacement.end
	}
	normalized.Write(body[lastEnd:])
	return normalized.Bytes()
}

type davETagElement struct {
	contentStart     int64
	text             strings.Builder
	hasNestedContent bool
}

type davETagTextReplacement struct {
	start int64
	end   int64
	value []byte
}

func isBareDAVETag(value string) bool {
	return value != "" && !strings.HasPrefix(value, "W/") && !strings.ContainsRune(value, '"') && !strings.ContainsRune(value, '\\') && !strings.ContainsFunc(value, unicode.IsSpace)
}

var _ http.RoundTripper = (*davETagCompatibilityTransport)(nil)
