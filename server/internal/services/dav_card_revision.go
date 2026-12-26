package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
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
	if card == nil {
		return ""
	}
	normalized := maps.Clone(card)
	delete(normalized, vcard.FieldRevision)
	delete(normalized, vcard.FieldProductID)
	// BuildContactCardDAVV3 renames this property. Inspect the original
	// version before normalizing it and never choose between aliases.
	versions, extensions := card[vcard.FieldVersion], card["X-ANNIVERSARY"]
	if len(versions) == 1 && versions[0] != nil && versions[0].Value == "3.0" && versions[0].Group == "" && len(versions[0].Params) == 0 &&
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
	if err := vcard.NewEncoder(digest).Encode(normalized); err != nil {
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
	return &matches[0], nil
}

func strongDavRevision(tag string) bool {
	return isBareDAVETag(tag) && !strings.ContainsAny(tag, "\x00\x7f")
}

var errDavRevisionIncomplete = fmt.Errorf("%w: incomplete revision", errDavObjectChanged)
var errDavIndependentRevision = fmt.Errorf("%w: independent revision", errDavObjectChanged)

// A missing response can mean either the previous revision survived, or
// our last write succeeded. Never borrow a new ETag from a same-UID edit.
func (c *davWriteCondition) recoverRevision(ctx context.Context, client CardDAVClient, sub *models.AddressBookSubscription, state models.ContactSubscriptionState, uid string, outgoing vcard.Card) error {
	obj, err := client.GetAddressObject(ctx, state.DistantURI)
	// A server-assigned Location may leave a 404 or a different card
	// at the old href. In either case a lost receipt can be recovered
	// only from a unique same-book UID and the exact staged content.
	missing := err != nil && c.status == http.StatusNotFound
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
			return err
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
	canReplaceRejected := state.RetiringUID == nil && state.CardDigest == "" && obj.ETag == state.RejectedEtag
	known := !missing && !reused && samePath && (obj.ETag == state.DistantEtag || canReplaceRejected)
	if state.CardDigest != "" {
		// Only the exact staged representation can stand in for a lost
		// receipt. A known base ETag alone only permits a conditional PUT.
		c.confirmed = state.CardDigest == davCardDigest(obj.Card)
		known = known || c.confirmed
	} else if !known && state.DistantEtag == "" && outgoing != nil {
		// Pre-migration rows have no digest. A legacy write may populate
		// an empty shell or confirm an identical card, never replace data.
		digest := davCardDigest(outgoing)
		known = len(obj.Card) == 1 && len(obj.Card[vcard.FieldUID]) == 1 || digest != "" && digest == davCardDigest(obj.Card)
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
