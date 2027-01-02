package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/models"
)

// A UID identifies a person, not a version. Retain only a digest of the
// representation until its strong ETag is known. The encoder sorts keys and
// parameters. Normalize the equivalent date and default name forms returned
// by CardDAV servers without changing the exported card.
func davCardDigest(card vcard.Card) string {
	return encodedDavDigest(card, false)
}

// New receipts must describe the wire, including the conversion of CRLF
// and CR to a single logical newline. Old digests remain read-only inputs.
func encodedDavDigest(card vcard.Card, legacy bool) string {
	if card == nil {
		return ""
	}
	normalized := maps.Clone(card)
	delete(normalized, vcard.FieldRevision)
	delete(normalized, vcard.FieldProductID)
	// BuildContactCardDAVV3 renames this property. Inspect the original
	// version before normalizing it and never choose between aliases.
	extensions := card["X-ANNIVERSARY"]
	if davCardVersion(card) == "3.0" &&
		len(card[vcard.FieldAnniversary]) == 0 && len(extensions) == 1 && extensions[0] != nil {
		if field := davCalendarField(vcard.FieldAnniversary, extensions[0]); field != extensions[0] {
			normalized[vcard.FieldAnniversary] = []*vcard.Field{field}
			delete(normalized, "X-ANNIVERSARY")
		}
	}
	normalized.SetValue(vcard.FieldVersion, "4.0")
	if normalized.Get(vcard.FieldKind) == nil {
		normalized.SetKind(vcard.KindIndividual)
	}
	if normalized.Get(vcard.FieldName) == nil {
		normalized.SetName(&vcard.Name{GivenName: card.Value(vcard.FieldFormattedName)})
	}
	for _, key := range []string{vcard.FieldBirthday, vcard.FieldAnniversary} {
		if fields := card[key]; len(fields) == 1 && fields[0] != nil {
			normalized[key] = []*vcard.Field{davCalendarField(key, fields[0])}
		}
	}
	digest := sha256.New()
	encoder := vcard.NewEncoder(digest)
	encode := encoder.EncodeWireRevision
	if legacy {
		encode = encoder.EncodeRevision
	}
	if err := encode(normalized); err != nil {
		return ""
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// Preserve groups and independent parameters. Replacing the whole field
// with SetValue would grant ownership of revisions edited by somebody else.
// Keep the historical digest of our own exports (basic BDAY, extended
// ANNIVERSARY) so a PUT staged before upgrade can still be acknowledged.
func davCalendarField(key string, field *vcard.Field) *vcard.Field {
	if values, ok := field.Params["VALUE"]; ok && (len(values) != 1 || !strings.EqualFold(values[0], "date-and-or-time")) {
		return field
	}
	y, m, d := parseBirthdayString(field.Value)
	if m == 0 || d == 0 {
		return field
	}
	full := fmt.Sprintf("%04d-%02d-%02d", y, m, d)
	if y == 0 {
		full = fmt.Sprintf("--%02d-%02d", m, d)
	}
	basic := strings.ReplaceAll(full, "-", "")
	if y == 0 {
		basic = "--" + basic
	}
	if field.Value != full && field.Value != basic {
		return field
	}
	copy := *field
	copy.Params = maps.Clone(field.Params)
	delete(copy.Params, "VALUE")
	// RFC 6350 §5.8 defaults to Gregorian. A server may make that
	// explicit, but a different or ambiguous scale is a new revision.
	if scale := copy.Params["CALSCALE"]; len(scale) == 1 && strings.EqualFold(scale[0], "gregorian") {
		delete(copy.Params, "CALSCALE")
	}
	if marker := copy.Params[vcardParamAppleOmitYear]; y != 0 && len(marker) == 1 && marker[0] == full[:4] {
		delete(copy.Params, vcardParamAppleOmitYear)
		y, basic = 0, basic[4:]
		basic = "--" + basic
	}
	copy.Value = basic
	if key == vcard.FieldAnniversary && y != 0 {
		copy.Value = full
	}
	return &copy
}

// BuildContactCardDAVV3 adds internet only where missing. On a card with
// both explicit and default types, that loses the distinction between the
// two. Bind the projected content before sending instead of guessing subsets
// on recovery. Never use the alternate digest to compare two v4 exports.
func davExportDigest(card vcard.Card) string {
	return davProjectionDigest(card, davCardDigest)
}

func davProjectionDigest(card vcard.Card, digest func(vcard.Card) string) string {
	exact := digest(card)
	emails := card[vcard.FieldEmail]
	var explicit int
	for _, email := range emails {
		if email.Params.HasType("internet") {
			explicit++
		}
	}
	if exact == "" || explicit == 0 || explicit == len(emails) {
		return exact
	}
	projected := maps.Clone(card)
	fields := slices.Clone(emails)
	for i, email := range fields {
		if !email.Params.HasType("internet") {
			copy := *email
			copy.Params = cloneVCardParams(email.Params)
			copy.Params.Add(vcard.ParamType, "internet")
			fields[i] = &copy
		}
	}
	projected[vcard.FieldEmail] = fields
	return exact + ":" + digest(projected)
}

func sameDavExport(a, b string) bool {
	left, _, _ := strings.Cut(a, ":")
	right, _, _ := strings.Cut(b, ":")
	return left != "" && left == right
}

// Compare local exports only. Before UID types were recorded we emitted
// opaque text IDs without VALUE=text. That encoding change alone must not
// resend an accepted PUT. Remote receipts still require matchesDavCard.
func sameDavSubscriptionExport(state models.ContactSubscriptionState, card vcard.Card, staged, current string) bool {
	if sameDavExport(staged, current) {
		return true
	}
	if staged == "" {
		return false
	}
	if sameDavExport(staged, encodedDavDigest(card, true)) {
		return true
	}

	// addSocialVCardFields always exports the handle. Older versions did
	// not derive an IMPP for a cid with a quoted word, and classified the
	// same value as text when the remote UID type was unknown. Recreate
	// that producer as a whole, never remove properties from a receipt.
	quotedCID := func(f *vcard.Field) bool {
		return f != nil && len(f.Value) >= 4 && strings.EqualFold(f.Value[:4], "cid:") && strings.Contains(f.Value, "%22")
	}
	uid := card.Get(vcard.FieldUID)
	inferred := state.UIDIsText == nil && uid != nil
	wasText := inferred && uid.Params.Get(vcard.ParamValue) == "" && quotedCID(uid)
	impps := card[vcard.FieldIMPP]
	legacy := maps.Clone(card)
	if slices.ContainsFunc(impps, quotedCID) || wasText {
		legacy[vcard.FieldIMPP] = slices.DeleteFunc(slices.Clone(impps), quotedCID)
		if wasText {
			legacy.Set(vcard.FieldUID, &vcard.Field{Value: uid.Value, Params: vcard.Params{vcard.ParamValue: {"text"}}})
		}
		if sameDavExport(staged, encodedDavDigest(legacy, true)) {
			return true
		}
	}
	if !inferred || !wasText && uid.Params.Get(vcard.ParamValue) != "text" {
		return false
	}
	legacy.SetValue(vcard.FieldUID, uid.Value)
	return sameDavExport(staged, encodedDavDigest(legacy, true))
}

// Keep historical digests readable. A receipt must match the entire
// export, including UID group, value and any independent parameters.
func matchesDavCard(staged string, card vcard.Card) bool {
	digest, projected, _ := strings.Cut(staged, ":")
	// Digest normalization erases VERSION. It cannot establish that
	// a GET or REPORT actually returned a single supported representation.
	version := davCardVersion(card)
	if digest == "" || version == "" {
		return false
	}
	if matchesDavProjection(card, version, digest, projected) {
		return true
	}
	// Servers can change the case of VALUE or spell out a default. Our
	// v4 writer marks text explicitly and leaves a URI unmarked. Rebuild
	// only that spelling, without guessing a type from the UID bytes.
	uid := card.Get(vcard.FieldUID)
	if uid == nil {
		return false
	}
	values, declared := uid.Params[vcard.ParamValue]
	copy := *uid
	copy.Params = cloneVCardParams(uid.Params)
	switch {
	case !declared && version == "3.0",
		len(values) == 1 && strings.EqualFold(values[0], "text") && values[0] != "text":
		copy.Params.Set(vcard.ParamValue, "text")
	case version == "4.0" && len(values) == 1 && strings.EqualFold(values[0], "uri") && vcard.ValidateURI(uid.Value) == nil:
		delete(copy.Params, vcard.ParamValue)
	default:
		return false
	}
	original := maps.Clone(card)
	original.Set(vcard.FieldUID, &copy)
	return matchesDavProjection(original, version, digest, projected)
}

// Reverse the lossless EMAIL and TEL conversions in BuildContactCardDAVV3.
func matchesDavProjection(card vcard.Card, version, digest, projected string) bool {
	return matchesDavFields(card, version, digest, projected, encodedDavDigest)
}

// Only property conflict checks ignore order. Keep full-card receipts bound
// to their original representation, including the order sent on the wire.
func davPropertyDigest(card vcard.Card, legacy bool) string {
	var values []string
	for key, fields := range card {
		for _, field := range fields {
			if field == nil {
				return ""
			}
			// Include the property name, group and parameters in every entry.
			d := encodedDavDigest(vcard.Card{key: {field}}, legacy)
			if d == "" {
				return ""
			}
			values = append(values, d)
		}
	}
	slices.Sort(values)
	sum := sha256.Sum256([]byte(strings.Join(values, "")))
	return hex.EncodeToString(sum[:])
}

func matchesDavFields(card vcard.Card, version, digest, projected string, encode func(vcard.Card, bool) string) bool {
	matches := func(c vcard.Card, alternate string) bool {
		for _, legacy := range []bool{false, true} {
			if got := encode(c, legacy); got != "" && (got == digest || got == alternate) {
				return true
			}
		}
		return false
	}
	if matches(card, "") {
		return true
	}
	if version != "3.0" {
		return false
	}
	original := maps.Clone(card)
	var hasPreference, hasInternet bool
	for _, key := range []string{vcard.FieldEmail, vcard.FieldTelephone} {
		fields := card[key]
		if len(fields) == 0 {
			continue
		}
		copies := make([]*vcard.Field, len(fields))
		for i, field := range fields {
			if field == nil {
				return false
			}
			copy := *field
			copy.Params = cloneVCardParams(field.Params)
			types := copy.Params[vcard.ParamType]
			retained := types[:0]
			internet, preferred := false, false
			for _, value := range types {
				switch {
				case key == vcard.FieldEmail && strings.EqualFold(value, "internet"):
					if internet {
						return false
					}
					internet, hasInternet = true, true
					retained = append(retained, value)
				case strings.EqualFold(value, "pref"):
					if preferred {
						return false
					}
					if _, present := copy.Params[vcard.ParamPreferred]; present {
						return false
					}
					preferred, hasPreference = true, true
					copy.Params.Set(vcard.ParamPreferred, "1")
				default:
					retained = append(retained, value)
				}
			}
			if len(retained) == 0 {
				delete(copy.Params, vcard.ParamType)
			} else {
				copy.Params[vcard.ParamType] = retained
			}
			copies[i] = &copy
		}
		original[key] = copies
	}
	// An email may already have TYPE=internet in the staged v4 card.
	// Check the preference conversion separately before removing defaults.
	if hasPreference || projected != "" {
		if matches(original, projected) {
			return true
		}
	}
	if !hasInternet {
		return false
	}
	// Old attempts only retain the exact digest. The v3 builder appends
	// pref before adding a missing internet. An earlier internet on a
	// preferred address can therefore restore the explicit type. Require
	// the full original digest even for this historical representation.
	var explicit []*vcard.Field
	for i, email := range original[vcard.FieldEmail] {
		values := card[vcard.FieldEmail][i].Params[vcard.ParamType]
		if projected == "" && len(values) == 2 && strings.EqualFold(values[0], "internet") && strings.EqualFold(values[1], "pref") {
			explicit = append(explicit, email)
			continue
		}
		removeInternetType(email)
	}
	if matches(original, "") {
		return true
	}
	if len(explicit) == 0 {
		return false
	}
	for _, email := range explicit {
		removeInternetType(email)
	}
	return matches(original, "")
}

func removeInternetType(email *vcard.Field) {
	types := slices.DeleteFunc(email.Params[vcard.ParamType], func(t string) bool {
		return strings.EqualFold(t, "internet")
	})
	if len(types) == 0 {
		delete(email.Params, vcard.ParamType)
	} else {
		email.Params[vcard.ParamType] = types
	}
}

// ValidDavCardIdentity checks every declaration before a resource can
// establish ownership. Devices may omit UID and receive a server ID.
func ValidDavCardIdentity(card vcard.Card) bool { return davCardVersion(card) != "" }

func validDavUID(card vcard.Card) bool {
	ids, present := card[vcard.FieldUID]
	return !present || len(ids) == 1 && ids[0] != nil && strings.TrimSpace(ids[0].Value) != "" && ids[0].Params.Get("ENCODING") == ""
}

func davCardVersion(card vcard.Card) string {
	if !validDavUID(card) {
		return ""
	}
	versions := card[vcard.FieldVersion]
	if len(versions) != 1 || versions[0] == nil || versions[0].Group != "" || len(versions[0].Params) != 0 {
		return ""
	}
	switch versions[0].Value {
	case "3.0", "4.0":
		return versions[0].Value
	}
	return ""
}

// A server can choose a different Location and lose the PUT response.
// Search only this book, and never import data on a push-only subscription.
func findPublishedDavCard(ctx context.Context, client CardDAVClient, sub *models.AddressBookSubscription, uid string) (*carddav.AddressObject, error) {
	book := sub.AddressBookPath
	if book == "" {
		book = sub.URI
	}
	matches, err := client.QueryAddressBook(ctx, book, &carddav.AddressBookQuery{
		DataRequest: carddav.AddressDataRequest{AllProp: true},
		PropFilters: []carddav.PropFilter{{Name: vcard.FieldUID, TextMatches: []carddav.TextMatch{{Text: uid, MatchType: carddav.MatchEquals}}}},
		Limit:       2,
	})
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, nil
	}
	if len(matches) != 1 || !matchesDavBook(matches[0].Path, sub) || matches[0].Card.Value(vcard.FieldUID) != uid {
		return nil, errDavObjectChanged
	}
	if !ValidDavCardIdentity(matches[0].Card) {
		return nil, errDavIndependentRevision
	}
	return &matches[0], nil
}

func strongDavRevision(tag string) bool {
	return isBareDAVETag(tag) && !strings.ContainsAny(tag, "\x00\x7f")
}

var errDavRevisionIncomplete = fmt.Errorf("%w: incomplete revision", errDavObjectChanged)
var errDavIndependentRevision = fmt.Errorf("%w: independent revision", errDavObjectChanged)

func (c *davWriteCondition) readbackError(state models.ContactSubscriptionState, err error) error {
	if state.RetiringUID != nil && errors.Is(err, errDavIndependentRevision) {
		c.withdrawal = davPathNeedsCheck
		return errDavPublicationGone
	}
	return err
}

// A missing response can mean either the previous revision survived, or
// our last write succeeded. Never borrow a new ETag from a same-UID edit.
func (c *davWriteCondition) recoverRevision(ctx context.Context, client CardDAVClient, sub *models.AddressBookSubscription, state models.ContactSubscriptionState, uid string, outgoing vcard.Card) error {
	obj, err := client.GetAddressObject(ctx, state.DistantURI)
	// A server-assigned Location may leave a 404 or a different card
	// at the old href. In either case a lost receipt can be recovered
	// only from a unique same-book UID and the exact staged content.
	missing := err != nil && c.status == http.StatusNotFound
	// A legacy server may have created a bare UID shell. Only that
	// specific unversioned representation can establish a legacy base.
	if err == nil && obj != nil && !ValidDavCardIdentity(obj.Card) && len(obj.Card) > 0 && !(len(obj.Card) == 1 && len(obj.Card[vcard.FieldUID]) == 1 && validDavUID(obj.Card)) {
		return c.readbackError(state, errDavIndependentRevision)
	}
	reused := err == nil && obj != nil && obj.Card.Value(vcard.FieldUID) != "" && obj.Card.Value(vcard.FieldUID) != uid
	// Remember who occupies the requested href separately from where a
	// staged PUT actually landed. A different UID alone (or a redirect)
	// cannot confirm a replacement, and a lost receipt still requires
	// the same-book UID and digest lookup below.
	replaced := reused && strongDavRevision(obj.ETag) && obj.ETag != state.DistantEtag &&
		sameDavObjectURI(sub, state.DistantURI, obj.Path)
	if state.RetiringUID != nil {
		if reused {
			// A UID search may prove the staged card absent even though
			// this GET did not supply a usable version for the occupant.
			c.withdrawal = davPathNeedsCheck
			if replaced {
				c.withdrawal = davPathReused
			}
		}
		if confirmedDavVersion(state) && (missing || c.withdrawal == davPathReused) {
			return errDavPublicationGone
		}
	}
	if (missing || reused) && uid != "" && state.CardDigest != "" {
		obj, err = findPublishedDavCard(ctx, client, sub, uid)
		if err != nil {
			return c.readbackError(state, err)
		}
		if obj == nil {
			if state.RetiringUID != nil {
				return errDavPublicationGone
			}
			// Only a successful, empty UID search rules out a lost
			// server-assigned Location. Stage the latest export under
			// the same lease, with If-None-Match even at a fresh href.
			if state.PendingCreate && outgoing != nil && (missing || replaced) {
				if replaced {
					c.path = davCreatePath(sub, uuid.NewString())
				}
				return nil
			}
			return errDavRevisionIncomplete
		}
		if reused && sameDavObjectURI(sub, state.DistantURI, obj.Path) {
			return errDavObjectChanged
		}
	}
	if err != nil {
		if errors.Is(err, errDavObjectChanged) || c.status >= 200 && c.status < 300 {
			return c.readbackError(state, err)
		}
		// An optional lookup of a previously rejected conflict may fail. The
		// last confirmed ETag still protects a conditional write in that case.
		if state.CardDigest == "" && strongDavRevision(state.DistantEtag) {
			c.etag = state.DistantEtag
			return nil
		}
		return err
	}
	// A successful status can still lack the card or a usable version.
	// This cannot prove a conflict or acknowledge the outgoing change.
	if obj == nil || obj.Card.Value(vcard.FieldUID) == "" || !strongDavRevision(obj.ETag) {
		return errDavRevisionIncomplete
	}
	if uid == "" || obj.Card.Value(vcard.FieldUID) != uid {
		return errDavObjectChanged
	}
	if obj.Path != "" && obj.Path != state.DistantURI {
		if !matchesDavBook(obj.Path, sub) {
			return errDavObjectChanged
		}
		c.path = obj.Path
	}
	// ETags can be compared only within the same resource.
	samePath := sameDavObjectURI(sub, state.DistantURI, c.path)
	// A concurrent REPORT can record a local-wins conflict while a PUT
	// is in flight. It cannot change the base of that uncertain request.
	canReplaceRejected := state.RetiringUID == nil && state.CardDigest == "" && obj.ETag == state.RejectedEtag && davCardVersion(obj.Card) != ""
	known := !missing && !reused && samePath && (obj.ETag == state.DistantEtag || canReplaceRejected)
	if state.CardDigest != "" {
		// Only the exact staged representation can stand in for a lost
		// receipt. A known base ETag alone only permits a conditional PUT.
		c.confirmed = matchesDavCard(state.CardDigest, obj.Card)
		known = c.confirmed || known && davCardVersion(obj.Card) != ""
	} else if !known && state.DistantEtag == "" && outgoing != nil {
		// Pre-migration rows have no digest. A legacy write may populate
		// an empty shell or confirm an identical card, never replace data.
		digest := davExportDigest(outgoing)
		known = len(obj.Card) == 1 && len(obj.Card[vcard.FieldUID]) == 1 || matchesDavCard(digest, obj.Card)
	}
	if !known {
		// A unique strong revision with different content is now an
		// independent edit. Forget our withdrawal, never delete that edit.
		if davCardDigest(obj.Card) != "" {
			if state.RetiringUID != nil {
				return errDavPublicationGone
			}
			return errDavIndependentRevision
		}
		return errDavObjectChanged
	}
	c.etag = obj.ETag
	return nil
}
