package mcp

import "encoding/json"

func stringProp(description string) map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": description}
}

func integerProp(description string) map[string]interface{} {
	return map[string]interface{}{"type": "integer", "description": description}
}

func numberProp(description string) map[string]interface{} {
	return map[string]interface{}{"type": "number", "description": description}
}

func booleanProp(description string) map[string]interface{} {
	return map[string]interface{}{"type": "boolean", "description": description}
}

func writeAnnotations(destructive bool) map[string]interface{} {
	return map[string]interface{}{"readOnlyHint": false, "destructiveHint": destructive, "openWorldHint": false}
}

func contactProps(extra map[string]interface{}) map[string]interface{} {
	props := map[string]interface{}{
		"vault_id":   stringProp("Vault id from get_current_context."),
		"contact_id": stringProp("Contact id from find_contact."),
	}
	for key, value := range extra {
		props[key] = value
	}
	return props
}

func dateProps(labelDescription string) map[string]interface{} {
	return contactProps(map[string]interface{}{
		"label":  stringProp(labelDescription),
		"year":   integerProp("Year, omit when unknown."),
		"month":  integerProp("Month 1-12."),
		"day":    integerProp("Day of month."),
		"remind": booleanProp("Create a yearly reminder. Defaults to true."),
	})
}

func contactToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "find_contact",
			Title:       "Find Contact",
			Description: "Find contacts in a vault by name. Every word must match a first, middle, last, maiden name or nickname (case-insensitive). Call this before creating a contact.",
			InputSchema: objectSchema(map[string]interface{}{"vault_id": stringProp("Vault id."), "name": stringProp("Name or part of a name.")}, []string{"vault_id", "name"}),
			Annotations: readOnlyAnnotations(),
		},
		{
			Name:        "list_contact_options",
			Title:       "List Contact Options",
			Description: "List ids accepted by the contact tools in a vault: important date types, gift occasions, gift states, address types, genders, pronouns, relationship types and contact information types (with their email/phone/social kind).",
			InputSchema: objectSchema(map[string]interface{}{"vault_id": stringProp("Vault id.")}, []string{"vault_id"}),
			Annotations: readOnlyAnnotations(),
		},
		{
			Name:        "create_contact",
			Title:       "Create Contact",
			Description: "Create a new contact. Fails and returns the similar existing contacts when the name already matches one; never use this to update a contact.",
			InputSchema: objectSchema(map[string]interface{}{
				"vault_id":        stringProp("Vault id."),
				"first_name":      stringProp("First name."),
				"last_name":       stringProp("Last name."),
				"middle_name":     stringProp("Middle name."),
				"nickname":        stringProp("Nickname."),
				"allow_duplicate": booleanProp("Create even if similar contacts exist. Only after the user confirmed it is a different person."),
			}, []string{"vault_id", "first_name"}),
			Annotations: writeAnnotations(false),
		},
		{
			Name:        "update_contact",
			Title:       "Update Contact",
			Description: "Change name fields, gender or pronoun of an existing contact. Omitted fields keep their current value.",
			InputSchema: objectSchema(contactProps(map[string]interface{}{
				"first_name": stringProp(""), "last_name": stringProp(""), "middle_name": stringProp(""),
				"nickname": stringProp(""), "maiden_name": stringProp(""), "prefix": stringProp(""), "suffix": stringProp(""),
				"gender_id":  integerProp("Gender id from list_contact_options."),
				"pronoun_id": integerProp("Pronoun id from list_contact_options."),
			}), []string{"vault_id", "contact_id"}),
			Annotations: writeAnnotations(false),
		},
		{
			Name:        "merge_contacts",
			Title:       "Merge Contacts",
			Description: "Merge a duplicate contact into contact_id. Without confirm=true it only returns a preview with a review_token. Confirming requires that review_token; it is rejected if the contacts changed since the preview. The duplicate's notes, dates and other data move to contact_id and the duplicate is removed.",
			InputSchema: objectSchema(map[string]interface{}{
				"vault_id":             stringProp("Vault id."),
				"contact_id":           stringProp("Contact to keep."),
				"duplicate_contact_id": stringProp("Contact merged into contact_id and then removed."),
				"field_choices":        map[string]interface{}{"type": "object", "additionalProperties": map[string]interface{}{"type": "string"}, "description": "For each conflicting field key from the preview, the contact id whose value to keep."},
				"review_token":         stringProp("review_token from the preview the user approved. Required with confirm=true."),
				"confirm":              booleanProp("Perform the merge. Only after the user approved the preview."),
			}, []string{"vault_id", "contact_id", "duplicate_contact_id"}),
			Annotations: writeAnnotations(true),
		},
		{
			Name:        "add_note",
			Title:       "Add Note",
			Description: "Add a free-text note to a contact. Use this for facts about the person.",
			InputSchema: objectSchema(contactProps(map[string]interface{}{"title": stringProp("Optional title."), "body": stringProp("Note text (markdown).")}), []string{"vault_id", "contact_id", "body"}),
			Annotations: writeAnnotations(false),
		},
		{
			Name:        "set_birthday",
			Title:       "Set Birthday",
			Description: "Set the contact's own birthday, replacing an existing one. Not for birthdays of other people.",
			InputSchema: objectSchema(dateProps("Optional label, defaults to the vault's birthdate type."), []string{"vault_id", "contact_id", "month", "day"}),
			Annotations: writeAnnotations(false),
		},
		{
			Name:        "add_important_date",
			Title:       "Add Important Date",
			Description: "Add one of the contact's own important dates, such as a wedding or anniversary.",
			InputSchema: objectSchema(func() map[string]interface{} {
				props := dateProps("What the date is, e.g. Wedding.")
				props["type_id"] = integerProp("Optional important date type id from list_contact_options.")
				return props
			}(), []string{"vault_id", "contact_id", "label"}),
			Annotations: writeAnnotations(false),
		},
		{
			Name:        "add_address",
			Title:       "Add Address",
			Description: "Add an address to a contact. Pass latitude and longitude when you know the exact point; the server then keeps that pair and does not geocode the text.",
			InputSchema: objectSchema(contactProps(map[string]interface{}{
				"line_1": stringProp(""), "line_2": stringProp(""), "city": stringProp(""), "province": stringProp(""),
				"postal_code": stringProp(""), "country": stringProp(""),
				"address_type_id": integerProp("Optional address type id from list_contact_options."),
				"latitude":        numberProp("Optional exact latitude, -90 to 90. Send with longitude."),
				"longitude":       numberProp("Optional exact longitude, -180 to 180. Send with latitude."),
			}), []string{"vault_id", "contact_id"}),
			Annotations: writeAnnotations(false),
		},
		{
			Name:        "update_address",
			Title:       "Update Address",
			Description: "Change an address that already exists. Fields you leave out keep their stored value. Send latitude and longitude together to correct the pin.",
			InputSchema: objectSchema(contactProps(map[string]interface{}{
				"address_id": integerProp("Address id from the contact's address list."),
				"line_1":     stringProp(""), "line_2": stringProp(""), "city": stringProp(""), "province": stringProp(""),
				"postal_code": stringProp(""), "country": stringProp(""),
				"address_type_id": integerProp("Optional address type id from list_contact_options."),
				"latitude":        numberProp("Optional exact latitude, -90 to 90. Send with longitude."),
				"longitude":       numberProp("Optional exact longitude, -180 to 180. Send with latitude."),
			}), []string{"vault_id", "contact_id", "address_id"}),
			Annotations: writeAnnotations(false),
		},
		{
			Name:        "add_gift",
			Title:       "Add Gift",
			Description: "Record a gift or gift idea for a contact. For an idea, use the gift state labelled as an idea from list_contact_options.",
			InputSchema: objectSchema(contactProps(map[string]interface{}{
				"name":             stringProp("Gift name."),
				"description":      stringProp("Optional details."),
				"type":             map[string]interface{}{"type": "string", "enum": []string{"given", "received"}, "description": "Defaults to given."},
				"gift_occasion_id": integerProp("Gift occasion id from list_contact_options."),
				"gift_state_id":    integerProp("Gift state id from list_contact_options."),
			}), []string{"vault_id", "contact_id", "name", "gift_occasion_id", "gift_state_id"}),
			Annotations: writeAnnotations(false),
		},
		{
			Name:        "add_relationship",
			Title:       "Add Relationship",
			Description: "Link a contact to another contact (related_contact_id) or to a named person without a contact (external_contact_name).",
			InputSchema: objectSchema(contactProps(map[string]interface{}{
				"relationship_type_id":  integerProp("Relationship type id from list_contact_options."),
				"related_contact_id":    stringProp("Other contact id."),
				"external_contact_name": stringProp("Name of a person who is not a contact."),
			}), []string{"vault_id", "contact_id", "relationship_type_id"}),
			Annotations: writeAnnotations(false),
		},
	}
}

func decodeAndRun[T any](name string, raw json.RawMessage, run func(T) toolResult) toolResult {
	args, err := decodeParams[T](raw)
	if err != nil {
		return toolFailure("invalid "+name+" arguments", err.Error())
	}
	return run(args)
}

// Call runs a task-oriented tool. ok is false when name is not one of them.
func (t *ContactTools) Call(name string, raw json.RawMessage, userID, authorization string) (result toolResult, ok bool) {
	switch name {
	case "find_contact":
		return decodeAndRun(name, raw, func(a findContactArgs) toolResult { return t.findContact(userID, a) }), true
	case "list_contact_options":
		return decodeAndRun(name, raw, func(a vaultArgs) toolResult { return t.contactOptions(userID, a) }), true
	case "create_contact":
		return decodeAndRun(name, raw, func(a createContactArgs) toolResult { return t.createContact(userID, authorization, a) }), true
	case "update_contact":
		return decodeAndRun(name, raw, func(a updateContactArgs) toolResult { return t.updateContact(authorization, a) }), true
	case "merge_contacts":
		return decodeAndRun(name, raw, func(a mergeContactsArgs) toolResult { return t.mergeContacts(authorization, a) }), true
	case "add_note":
		return decodeAndRun(name, raw, func(a addNoteArgs) toolResult { return t.addNote(authorization, a) }), true
	case "set_birthday":
		return decodeAndRun(name, raw, func(a contactDateArgs) toolResult { return t.setBirthday(userID, authorization, a) }), true
	case "add_important_date":
		return decodeAndRun(name, raw, func(a contactDateArgs) toolResult { return t.addImportantDate(authorization, a) }), true
	case "add_address":
		return decodeAndRun(name, raw, func(a addAddressArgs) toolResult { return t.addAddress(authorization, a) }), true
	case "update_address":
		return decodeAndRun(name, raw, func(a updateAddressArgs) toolResult { return t.updateAddress(authorization, a) }), true
	case "add_gift":
		return decodeAndRun(name, raw, func(a addGiftArgs) toolResult { return t.addGift(authorization, a) }), true
	case "add_relationship":
		return decodeAndRun(name, raw, func(a addRelationshipArgs) toolResult { return t.addRelationship(authorization, a) }), true
	default:
		return toolResult{}, false
	}
}
