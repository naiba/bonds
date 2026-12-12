package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/utils"
	"gorm.io/gorm"
)

// ContactTools implements the task-oriented MCP tools for common personal-CRM
// writes. Every write goes through the existing /api route via ActionExecutor,
// so the caller's permissions, validation, feed entries and search indexing are
// exactly those of the web app. Only read-only lookups (candidate search and
// option lists) query the database directly, after a Viewer access check.
type ContactTools struct {
	db       *gorm.DB
	vaults   VaultAccessChecker
	executor *ActionExecutor
}

const maxContactCandidates = 20

func NewContactTools(db *gorm.DB, vaults VaultAccessChecker, executor *ActionExecutor) *ContactTools {
	return &ContactTools{db: db, vaults: vaults, executor: executor}
}

type ContactCandidate struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Nickname    string `json:"nickname,omitempty"`
	Listed      bool   `json:"listed"`
	ResourceURI string `json:"resource_uri"`
}

type findContactArgs struct {
	VaultID string `json:"vault_id"`
	Name    string `json:"name"`
}

type createContactArgs struct {
	VaultID        string `json:"vault_id"`
	FirstName      string `json:"first_name"`
	LastName       string `json:"last_name"`
	MiddleName     string `json:"middle_name"`
	Nickname       string `json:"nickname"`
	AllowDuplicate bool   `json:"allow_duplicate"`
}

type updateContactArgs struct {
	VaultID    string  `json:"vault_id"`
	ContactID  string  `json:"contact_id"`
	FirstName  *string `json:"first_name"`
	LastName   *string `json:"last_name"`
	MiddleName *string `json:"middle_name"`
	Nickname   *string `json:"nickname"`
	MaidenName *string `json:"maiden_name"`
	Prefix     *string `json:"prefix"`
	Suffix     *string `json:"suffix"`
	GenderID   *uint   `json:"gender_id"`
	PronounID  *uint   `json:"pronoun_id"`
}

type mergeContactsArgs struct {
	VaultID            string            `json:"vault_id"`
	ContactID          string            `json:"contact_id"`
	DuplicateContactID string            `json:"duplicate_contact_id"`
	FieldChoices       map[string]string `json:"field_choices"`
	ReviewToken        string            `json:"review_token"`
	Confirm            bool              `json:"confirm"`
}

type addNoteArgs struct {
	VaultID   string `json:"vault_id"`
	ContactID string `json:"contact_id"`
	Title     string `json:"title"`
	Body      string `json:"body"`
}

type contactDateArgs struct {
	VaultID   string `json:"vault_id"`
	ContactID string `json:"contact_id"`
	Label     string `json:"label"`
	TypeID    *uint  `json:"type_id"`
	Year      *int   `json:"year"`
	Month     *int   `json:"month"`
	Day       *int   `json:"day"`
	Remind    *bool  `json:"remind"`
}

type addAddressArgs struct {
	VaultID       string `json:"vault_id"`
	ContactID     string `json:"contact_id"`
	Line1         string `json:"line_1"`
	Line2         string `json:"line_2"`
	City          string `json:"city"`
	Province      string `json:"province"`
	PostalCode    string `json:"postal_code"`
	Country       string `json:"country"`
	AddressTypeID *uint  `json:"address_type_id"`
	// Latitude and Longitude are optional. When both are given the server
	// keeps them and skips geocoding, as the REST create route does.
	Latitude  *float64 `json:"latitude"`
	Longitude *float64 `json:"longitude"`
}

// updateAddressArgs carries only what the caller wants to change: a nil field
// keeps its stored value. The route is a full replace, so updateAddress reads
// the address first and sends the merged record.
type updateAddressArgs struct {
	VaultID       string   `json:"vault_id"`
	ContactID     string   `json:"contact_id"`
	AddressID     uint     `json:"address_id"`
	Line1         *string  `json:"line_1"`
	Line2         *string  `json:"line_2"`
	City          *string  `json:"city"`
	Province      *string  `json:"province"`
	PostalCode    *string  `json:"postal_code"`
	Country       *string  `json:"country"`
	AddressTypeID *uint    `json:"address_type_id"`
	Latitude      *float64 `json:"latitude"`
	Longitude     *float64 `json:"longitude"`
}

type addGiftArgs struct {
	VaultID        string `json:"vault_id"`
	ContactID      string `json:"contact_id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Type           string `json:"type"`
	GiftOccasionID uint   `json:"gift_occasion_id"`
	GiftStateID    uint   `json:"gift_state_id"`
}

type addRelationshipArgs struct {
	VaultID             string `json:"vault_id"`
	ContactID           string `json:"contact_id"`
	RelationshipTypeID  uint   `json:"relationship_type_id"`
	RelatedContactID    string `json:"related_contact_id"`
	ExternalContactName string `json:"external_contact_name"`
}

type vaultArgs struct {
	VaultID string `json:"vault_id"`
}

// routeFailure carries a non-2xx route response back to the model unchanged.
type routeFailure struct {
	Status int         `json:"status"`
	Body   interface{} `json:"body,omitempty"`
}

func (f *routeFailure) Error() string {
	return fmt.Sprintf("api returned status %d", f.Status)
}

func (t *ContactTools) route(authorization, method, path string, payload interface{}, out interface{}) error {
	result, err := t.executor.CallRoute(method, "/api"+path, payload, authorization)
	if err != nil {
		return err
	}
	if result.Status >= 400 {
		return &routeFailure{Status: result.Status, Body: result.Data}
	}
	if out == nil {
		return nil
	}
	encoded, err := json.Marshal(result.Data)
	if err != nil {
		return err
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		return err
	}
	return json.Unmarshal(envelope.Data, out)
}

func contactPath(vaultID, contactID string) string {
	return "/vaults/" + url.PathEscape(vaultID) + "/contacts/" + url.PathEscape(contactID)
}

func failure(message string, err error) toolResult {
	if rf, ok := err.(*routeFailure); ok {
		return toolFailure(message, rf)
	}
	return toolFailure(message, err.Error())
}

// FindContacts returns contacts in the vault whose name fields contain every
// whitespace-separated token of name (case-insensitive). Archived and unlisted
// contacts are included so duplicate detection cannot miss them.
func (t *ContactTools) FindContacts(userID, vaultID, name string) ([]ContactCandidate, error) {
	if vaultID == "" {
		return nil, fmt.Errorf("vault_id is required")
	}
	tokens := strings.Fields(strings.ToLower(name))
	if len(tokens) == 0 {
		return nil, fmt.Errorf("name is required")
	}
	if err := t.vaults.CheckUserVaultAccess(userID, vaultID, models.PermissionViewer); err != nil {
		return nil, err
	}
	query := t.db.Where("vault_id = ?", vaultID)
	for _, token := range tokens {
		like := "%" + token + "%"
		query = query.Where(t.db.Where("LOWER(first_name) LIKE ?", like).
			Or("LOWER(last_name) LIKE ?", like).
			Or("LOWER(middle_name) LIKE ?", like).
			Or("LOWER(nickname) LIKE ?", like).
			Or("LOWER(maiden_name) LIKE ?", like))
	}
	var contacts []models.Contact
	if err := query.Order("listed DESC, first_name ASC, last_name ASC").Limit(maxContactCandidates).Find(&contacts).Error; err != nil {
		return nil, err
	}
	nameOrder, err := services.GetUserNameOrder(t.db, userID)
	if err != nil {
		return nil, err
	}
	candidates := make([]ContactCandidate, 0, len(contacts))
	for i := range contacts {
		contact := &contacts[i]
		candidate := ContactCandidate{
			ID:          contact.ID,
			Name:        utils.FormatContactName(nameOrder, contact, ""),
			Listed:      contact.Listed,
			ResourceURI: "bonds://contact/" + contact.ID,
		}
		if contact.Nickname != nil {
			candidate.Nickname = *contact.Nickname
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

func (t *ContactTools) findContact(userID string, args findContactArgs) toolResult {
	candidates, err := t.FindContacts(userID, args.VaultID, args.Name)
	if err != nil {
		return failure("find_contact failed", err)
	}
	return toolSuccess(map[string]interface{}{"candidates": candidates, "total": len(candidates)})
}

func (t *ContactTools) createContact(userID, authorization string, args createContactArgs) toolResult {
	searchName := strings.TrimSpace(args.FirstName + " " + args.LastName)
	if searchName == "" {
		searchName = args.Nickname
	}
	if !args.AllowDuplicate && strings.TrimSpace(searchName) != "" {
		candidates, err := t.FindContacts(userID, args.VaultID, searchName)
		if err != nil {
			return failure("create_contact failed", err)
		}
		if len(candidates) > 0 {
			return toolFailure("similar contacts already exist; update one of them instead, or ask the user and retry with allow_duplicate=true if this really is a different person", map[string]interface{}{"candidates": candidates})
		}
	}
	payload := map[string]interface{}{
		"first_name":  args.FirstName,
		"last_name":   args.LastName,
		"middle_name": args.MiddleName,
		"nickname":    args.Nickname,
	}
	var contact map[string]interface{}
	if err := t.route(authorization, http.MethodPost, "/vaults/"+url.PathEscape(args.VaultID)+"/contacts", payload, &contact); err != nil {
		return failure("create_contact failed", err)
	}
	return toolSuccess(contact)
}

// contactUpdateFields are the UpdateContactRequest keys echoed back from the
// current contact. PUT /contacts/:id replaces the whole record, so omitting a
// key would clear it; update_contact therefore starts from the stored values.
var contactUpdateFields = []string{
	"first_name", "last_name", "middle_name", "nickname", "maiden_name", "prefix", "suffix",
	"gender_id", "pronoun_id", "template_id", "listed", "last_talked_to",
	"first_met_at", "first_met_date_precision", "first_met_year", "first_met_month", "first_met_day",
	"first_met_through_contact_id", "stay_in_touch_frequency_days", "needs_verification",
}

func (t *ContactTools) updateContact(authorization string, args updateContactArgs) toolResult {
	path := contactPath(args.VaultID, args.ContactID)
	var current map[string]interface{}
	if err := t.route(authorization, http.MethodGet, path, nil, &current); err != nil {
		return failure("update_contact failed", err)
	}
	payload := make(map[string]interface{}, len(contactUpdateFields))
	for _, key := range contactUpdateFields {
		if value, ok := current[key]; ok {
			payload[key] = value
		}
	}
	changes := map[string]*string{
		"first_name": args.FirstName, "last_name": args.LastName, "middle_name": args.MiddleName,
		"nickname": args.Nickname, "maiden_name": args.MaidenName, "prefix": args.Prefix, "suffix": args.Suffix,
	}
	for key, value := range changes {
		if value != nil {
			payload[key] = *value
		}
	}
	if args.GenderID != nil {
		payload["gender_id"] = *args.GenderID
	}
	if args.PronounID != nil {
		payload["pronoun_id"] = *args.PronounID
	}
	var updated map[string]interface{}
	if err := t.route(authorization, http.MethodPut, path, payload, &updated); err != nil {
		return failure("update_contact failed", err)
	}
	return toolSuccess(updated)
}

// mergeContacts previews unless confirm=true. A confirmed merge forwards the
// review_token from the preview the user saw; it must never fetch a fresh one,
// because the merge service compares that token against the current state to
// refuse merges whose data changed after review (contact_merge.go).
func (t *ContactTools) mergeContacts(authorization string, args mergeContactsArgs) toolResult {
	base := "/vaults/" + url.PathEscape(args.VaultID) + "/contacts/merge"
	request := map[string]interface{}{
		"target_contact_id":  args.ContactID,
		"source_contact_ids": []string{args.DuplicateContactID},
	}
	if args.Confirm {
		if args.ReviewToken == "" {
			return toolFailure("review_token is required: call merge_contacts without confirm first, show the preview to the user, then confirm with its review_token", nil)
		}
		request["review_token"] = args.ReviewToken
		request["field_choices"] = args.FieldChoices
		var merged map[string]interface{}
		if err := t.route(authorization, http.MethodPost, base, request, &merged); err != nil {
			return toolFailure("merge_contacts failed: nothing was merged; if the contacts changed since the preview, preview again and ask the user", errorDetails(err))
		}
		return toolSuccess(merged)
	}
	var preview struct {
		ReviewToken string                   `json:"review_token"`
		Fields      []map[string]interface{} `json:"fields"`
		Effects     map[string]interface{}   `json:"effects"`
		Blockers    []string                 `json:"blockers"`
	}
	if err := t.route(authorization, http.MethodPost, base+"/preview", request, &preview); err != nil {
		return failure("merge_contacts preview failed", err)
	}
	return toolSuccess(map[string]interface{}{
		"dry_run":      true,
		"review_token": preview.ReviewToken,
		"message":      "Nothing was merged. Show this preview to the user; after they agree, call merge_contacts again with confirm=true, this review_token, and a field_choices entry (field key -> contact id) for every conflicting field.",
		"preview":      preview,
	})
}

func errorDetails(err error) interface{} {
	if rf, ok := err.(*routeFailure); ok {
		return rf
	}
	return err.Error()
}

func (t *ContactTools) addNote(authorization string, args addNoteArgs) toolResult {
	payload := map[string]interface{}{"title": args.Title, "body": args.Body, "body_format": "markdown"}
	var note map[string]interface{}
	if err := t.route(authorization, http.MethodPost, contactPath(args.VaultID, args.ContactID)+"/notes", payload, &note); err != nil {
		return failure("add_note failed", err)
	}
	return toolSuccess(note)
}

func datePrecision(args contactDateArgs) string {
	switch {
	case args.Year != nil && args.Month != nil && args.Day != nil:
		return "full"
	case args.Year == nil && args.Month != nil && args.Day != nil:
		return "month_day"
	case args.Year != nil && args.Month != nil:
		return "month"
	default:
		return "year"
	}
}

func dateRequest(args contactDateArgs, typeID *uint) map[string]interface{} {
	remind := args.Remind == nil || *args.Remind
	return map[string]interface{}{
		"label":                          args.Label,
		"date_precision":                 datePrecision(args),
		"year":                           args.Year,
		"month":                          args.Month,
		"day":                            args.Day,
		"calendar_type":                  "gregorian",
		"contact_important_date_type_id": typeID,
		"remind_me":                      remind,
	}
}

// setBirthday writes the contact's own birthdate, updating the existing
// birthdate row instead of adding a second one.
func (t *ContactTools) setBirthday(userID, authorization string, args contactDateArgs) toolResult {
	if err := t.vaults.CheckUserVaultAccess(userID, args.VaultID, models.PermissionViewer); err != nil {
		return failure("set_birthday failed", err)
	}
	var birthdateType models.ContactImportantDateType
	if err := t.db.Where("vault_id = ? AND internal_type = ?", args.VaultID, "birthdate").First(&birthdateType).Error; err != nil {
		return toolFailure("set_birthday failed", "the vault has no birthdate date type")
	}
	path := contactPath(args.VaultID, args.ContactID)
	var contact struct {
		Birthdate *struct {
			ID uint `json:"id"`
		} `json:"birthdate"`
	}
	if err := t.route(authorization, http.MethodGet, path, nil, &contact); err != nil {
		return failure("set_birthday failed", err)
	}
	if args.Label == "" {
		args.Label = birthdateType.Label
	}
	request := dateRequest(args, &birthdateType.ID)
	var date map[string]interface{}
	var err error
	if contact.Birthdate != nil {
		err = t.route(authorization, http.MethodPut, fmt.Sprintf("%s/dates/%d", path, contact.Birthdate.ID), request, &date)
	} else {
		err = t.route(authorization, http.MethodPost, path+"/dates", request, &date)
	}
	if err != nil {
		return failure("set_birthday failed", err)
	}
	return toolSuccess(date)
}

func (t *ContactTools) addImportantDate(authorization string, args contactDateArgs) toolResult {
	var date map[string]interface{}
	if err := t.route(authorization, http.MethodPost, contactPath(args.VaultID, args.ContactID)+"/dates", dateRequest(args, args.TypeID), &date); err != nil {
		return failure("add_important_date failed", err)
	}
	return toolSuccess(date)
}

func (t *ContactTools) addAddress(authorization string, args addAddressArgs) toolResult {
	payload := map[string]interface{}{
		"line_1": args.Line1, "line_2": args.Line2, "city": args.City, "province": args.Province,
		"postal_code": args.PostalCode, "country": args.Country, "address_type_id": args.AddressTypeID,
		"latitude": args.Latitude, "longitude": args.Longitude,
	}
	var address map[string]interface{}
	if err := t.route(authorization, http.MethodPost, contactPath(args.VaultID, args.ContactID)+"/addresses", payload, &address); err != nil {
		return failure("add_address failed", err)
	}
	return toolSuccess(address)
}

// addressFields is one stored address as the list route returns it, holding
// only the fields update_address carries over into its full-replace PUT.
type addressFields struct {
	ID            uint     `json:"id"`
	Line1         string   `json:"line_1"`
	Line2         string   `json:"line_2"`
	City          string   `json:"city"`
	Province      string   `json:"province"`
	PostalCode    string   `json:"postal_code"`
	Country       string   `json:"country"`
	AddressTypeID *uint    `json:"address_type_id"`
	Latitude      *float64 `json:"latitude"`
	Longitude     *float64 `json:"longitude"`
	IsPastAddress bool     `json:"is_past_address"`
	DateFrom      *string  `json:"date_from"`
	DateTo        *string  `json:"date_to"`
}

func (t *ContactTools) updateAddress(authorization string, args updateAddressArgs) toolResult {
	path := contactPath(args.VaultID, args.ContactID)
	var addresses []addressFields
	if err := t.route(authorization, http.MethodGet, path+"/addresses", nil, &addresses); err != nil {
		return failure("update_address failed", err)
	}
	var current *addressFields
	for i := range addresses {
		if addresses[i].ID == args.AddressID {
			current = &addresses[i]
			break
		}
	}
	if current == nil {
		return toolFailure("update_address failed", fmt.Sprintf("no address %d on this contact", args.AddressID))
	}
	payload := map[string]interface{}{
		"line_1": current.Line1, "line_2": current.Line2, "city": current.City, "province": current.Province,
		"postal_code": current.PostalCode, "country": current.Country, "address_type_id": current.AddressTypeID,
		"latitude": current.Latitude, "longitude": current.Longitude,
		"is_past_address": current.IsPastAddress, "date_from": current.DateFrom, "date_to": current.DateTo,
	}
	for field, value := range map[string]*string{
		"line_1": args.Line1, "line_2": args.Line2, "city": args.City, "province": args.Province,
		"postal_code": args.PostalCode, "country": args.Country,
	} {
		if value != nil {
			payload[field] = *value
		}
	}
	if args.AddressTypeID != nil {
		payload["address_type_id"] = args.AddressTypeID
	}
	if args.Latitude != nil {
		payload["latitude"] = args.Latitude
	}
	if args.Longitude != nil {
		payload["longitude"] = args.Longitude
	}
	var address map[string]interface{}
	if err := t.route(authorization, http.MethodPut, fmt.Sprintf("%s/addresses/%d", path, args.AddressID), payload, &address); err != nil {
		return failure("update_address failed", err)
	}
	return toolSuccess(address)
}

func (t *ContactTools) addGift(authorization string, args addGiftArgs) toolResult {
	if args.Type == "" {
		args.Type = "given"
	}
	payload := map[string]interface{}{
		"name": args.Name, "description": args.Description, "type": args.Type,
		"gift_occasion_id": args.GiftOccasionID, "gift_state_id": args.GiftStateID,
	}
	var gift map[string]interface{}
	if err := t.route(authorization, http.MethodPost, contactPath(args.VaultID, args.ContactID)+"/gifts", payload, &gift); err != nil {
		return failure("add_gift failed", err)
	}
	return toolSuccess(gift)
}

func (t *ContactTools) addRelationship(authorization string, args addRelationshipArgs) toolResult {
	payload := map[string]interface{}{
		"relationship_type_id":  args.RelationshipTypeID,
		"related_contact_id":    args.RelatedContactID,
		"external_contact_name": args.ExternalContactName,
	}
	var relationship map[string]interface{}
	if err := t.route(authorization, http.MethodPost, contactPath(args.VaultID, args.ContactID)+"/relationships", payload, &relationship); err != nil {
		return failure("add_relationship failed", err)
	}
	return toolSuccess(relationship)
}

type contactOption struct {
	ID    uint   `json:"id"`
	Label string `json:"label"`
	// Type is the contact information kind (email, phone, social...), so agents can pick
	// the right type_id without relying on localized labels.
	Type string `json:"type,omitempty"`
}

func optionLabel(values ...*string) string {
	for _, value := range values {
		if value != nil && *value != "" {
			return *value
		}
	}
	return ""
}

// contactOptions lists the ids the write tools accept (date types, gift
// occasions/states, relationship types, address types, genders, pronouns,
// contact information types) for
// the vault's account, so the model never has to guess or discover routes.
func (t *ContactTools) contactOptions(userID string, args vaultArgs) toolResult {
	if err := t.vaults.CheckUserVaultAccess(userID, args.VaultID, models.PermissionViewer); err != nil {
		return failure("list_contact_options failed", err)
	}
	var vault models.Vault
	if err := t.db.Where("id = ?", args.VaultID).First(&vault).Error; err != nil {
		return failure("list_contact_options failed", err)
	}
	accountID := vault.AccountID
	var (
		dateTypes     []models.ContactImportantDateType
		occasions     []models.GiftOccasion
		states        []models.GiftState
		addressTypes  []models.AddressType
		genders       []models.Gender
		pronouns      []models.Pronoun
		relationTypes []models.RelationshipType
		infoTypes     []models.ContactInformationType
	)
	queries := []*gorm.DB{
		t.db.Where("vault_id = ?", args.VaultID).Order("id").Find(&dateTypes),
		t.db.Where("account_id = ?", accountID).Order("position, id").Find(&occasions),
		t.db.Where("account_id = ?", accountID).Order("position, id").Find(&states),
		t.db.Where("account_id = ?", accountID).Order("id").Find(&addressTypes),
		t.db.Where("account_id = ?", accountID).Order("id").Find(&genders),
		t.db.Where("account_id = ?", accountID).Order("id").Find(&pronouns),
		t.db.Joins("JOIN relationship_group_types ON relationship_group_types.id = relationship_types.relationship_group_type_id").
			Where("relationship_group_types.account_id = ?", accountID).Order("relationship_types.id").Find(&relationTypes),
		// Issue #324: the contactInformation action requires type_id, and without this list
		// agents guessed id 1 (Email) for phones and social profiles.
		t.db.Where("account_id = ?", accountID).Order("id").Find(&infoTypes),
	}
	for _, query := range queries {
		if query.Error != nil {
			return failure("list_contact_options failed", query.Error)
		}
	}
	options := map[string][]contactOption{
		"important_date_types": {}, "gift_occasions": {}, "gift_states": {}, "address_types": {},
		"genders": {}, "pronouns": {}, "relationship_types": {}, "contact_information_types": {},
	}
	for _, item := range dateTypes {
		options["important_date_types"] = append(options["important_date_types"], contactOption{ID: item.ID, Label: item.Label})
	}
	for _, item := range occasions {
		options["gift_occasions"] = append(options["gift_occasions"], contactOption{ID: item.ID, Label: optionLabel(item.Label)})
	}
	for _, item := range states {
		options["gift_states"] = append(options["gift_states"], contactOption{ID: item.ID, Label: optionLabel(item.Label)})
	}
	for _, item := range addressTypes {
		options["address_types"] = append(options["address_types"], contactOption{ID: item.ID, Label: optionLabel(item.Name)})
	}
	for _, item := range genders {
		options["genders"] = append(options["genders"], contactOption{ID: item.ID, Label: optionLabel(item.Name)})
	}
	for _, item := range pronouns {
		options["pronouns"] = append(options["pronouns"], contactOption{ID: item.ID, Label: optionLabel(item.Name)})
	}
	for _, item := range relationTypes {
		label := optionLabel(item.Name)
		if reverse := optionLabel(item.NameReverseRelationship); reverse != "" {
			label += " (reverse: " + reverse + ")"
		}
		options["relationship_types"] = append(options["relationship_types"], contactOption{ID: item.ID, Label: label})
	}
	for _, item := range infoTypes {
		options["contact_information_types"] = append(options["contact_information_types"],
			contactOption{ID: item.ID, Label: optionLabel(item.Name), Type: optionLabel(item.Type)})
	}
	return toolSuccess(options)
}
