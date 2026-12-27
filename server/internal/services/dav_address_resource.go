package services

import (
	"bytes"
	"context"
	"encoding/xml"
	"net/http"
	"net/url"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
)

// Only these two REPORTs carry complete cards. SyncCollection returns paths
// and versions and must not be interpreted as an empty address book.
type davResourceClient struct{ *carddav.Client }
type davAddressReport struct{}

func (c davResourceClient) QueryAddressBook(ctx context.Context, book string, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
	return c.Client.QueryAddressBook(context.WithValue(ctx, davAddressReport{}, true), book, query)
}

func (c davResourceClient) MultiGetAddressBook(ctx context.Context, book string, query *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
	return c.Client.MultiGetAddressBook(context.WithValue(ctx, davAddressReport{}, true), book, query)
}

// The client only decodes the first card, but an If-Match update or delete
// affects the entire resource. A second complete card is independent content.
// A truncated response proves neither ownership nor absence.
func checkDavAddressData(data []byte) error {
	data = bytes.TrimSpace(data)
	header, data, _ := bytes.Cut(data, []byte("\n"))
	if !bytes.EqualFold(bytes.TrimSuffix(header, []byte("\r")), []byte("BEGIN:VCARD")) {
		return errDavRevisionIncomplete
	}
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
		line = bytes.TrimSuffix(line, []byte("\r"))
		// The decoder unfolds before interpreting property names and
		// strips groups and parameters. A grouped END could otherwise
		// finish its card before the final END checked here.
		if len(data) > 0 && (data[0] == ' ' || data[0] == '\t') {
			line = bytes.Clone(line)
			for len(data) > 0 && (data[0] == ' ' || data[0] == '\t') {
				part, tail, _ := bytes.Cut(data[1:], []byte("\n"))
				line = append(line, bytes.TrimSuffix(part, []byte("\r"))...)
				data = tail
			}
		}
		key, _, _ := bytes.Cut(line, []byte(":"))
		key, _, _ = bytes.Cut(key, []byte(";"))
		if _, name, grouped := bytes.Cut(key, []byte(".")); grouped {
			key = name
		}
		if !bytes.EqualFold(key, []byte("END")) && !bytes.EqualFold(key, []byte("BEGIN")) {
			continue
		}
		if !bytes.EqualFold(line, []byte("END:VCARD")) {
			return errDavRevisionIncomplete
		}
		rest = bytes.TrimSpace(data)
		if len(rest) == 0 {
			return nil
		}
		if _, err := vcard.NewDecoder(bytes.NewReader(rest)).Decode(); err == nil {
			return errDavIndependentRevision
		}
		return errDavRevisionIncomplete
	}
	return errDavRevisionIncomplete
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
