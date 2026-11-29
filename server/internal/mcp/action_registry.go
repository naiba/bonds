package mcp

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
)

type ActionDefinition struct {
	ID          string   `json:"id"`
	Method      string   `json:"method"`
	Path        string   `json:"path"`
	Summary     string   `json:"summary,omitempty"`
	Description string   `json:"description"`
	PathParams  []string `json:"path_params"`
	ReadOnly    bool     `json:"read_only"`
	Destructive bool     `json:"destructive"`
	// RequiresConfirm marks actions that execute_action only runs with confirm=true.
	RequiresConfirm bool `json:"requires_confirm"`
}

// ActionDescription is the describe_capability payload: the registry entry plus
// the request contract taken from the generated swagger document.
type ActionDescription struct {
	ActionDefinition
	QueryParams    []ActionParameter      `json:"query_params,omitempty"`
	RequestBody    map[string]interface{} `json:"request_body,omitempty"`
	RequiredFields []string               `json:"required_fields,omitempty"`
	Hint           string                 `json:"hint,omitempty"`
}

type ActionParameter struct {
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	Required    bool   `json:"required"`
	Description string `json:"description,omitempty"`
}

type ActionRegistry struct {
	actions     []ActionDefinition
	byID        map[string]ActionDefinition
	operations  map[string]swaggerOperation
	definitions map[string]map[string]interface{}
}

// createContactActionID is the raw contact creation route. It requires
// confirmation because "create" was used by agents as a fallback for "update",
// silently producing duplicate contacts (issue #311).
const createContactActionID = "post_vaults_by_vault_id_contacts"

func NewActionRegistry(e *echo.Echo) *ActionRegistry {
	routes := e.Router().Routes()
	actions := make([]ActionDefinition, 0, len(routes))
	seen := make(map[string]int)
	for _, route := range routes {
		if !strings.HasPrefix(route.Path, "/api") {
			continue
		}
		if route.Method == echo.RouteNotFound {
			continue
		}
		id := actionID(route.Method, route.Path)
		if n := seen[id]; n > 0 {
			seen[id] = n + 1
			id = id + "_" + strconv.Itoa(n+1)
		} else {
			seen[id] = 1
		}
		actions = append(actions, ActionDefinition{
			ID:              id,
			Method:          route.Method,
			Path:            route.Path,
			Description:     route.Method + " " + route.Path,
			PathParams:      extractPathParams(route.Path),
			ReadOnly:        route.Method == "GET" || route.Method == "HEAD" || route.Method == "OPTIONS",
			Destructive:     route.Method == "DELETE",
			RequiresConfirm: route.Method == "DELETE" || id == createContactActionID,
		})
	}
	sort.Slice(actions, func(i, j int) bool {
		if actions[i].Path == actions[j].Path {
			return actions[i].Method < actions[j].Method
		}
		return actions[i].Path < actions[j].Path
	})
	byID := make(map[string]ActionDefinition, len(actions))
	for _, action := range actions {
		byID[action.ID] = action
	}
	return &ActionRegistry{actions: actions, byID: byID}
}

type swaggerDocument struct {
	BasePath    string                                 `json:"basePath"`
	Paths       map[string]map[string]swaggerOperation `json:"paths"`
	Definitions map[string]map[string]interface{}      `json:"definitions"`
}

type swaggerOperation struct {
	Summary     string             `json:"summary"`
	Description string             `json:"description"`
	Parameters  []swaggerParameter `json:"parameters"`
}

type swaggerParameter struct {
	Name        string                 `json:"name"`
	In          string                 `json:"in"`
	Required    bool                   `json:"required"`
	Type        string                 `json:"type"`
	Description string                 `json:"description"`
	Schema      map[string]interface{} `json:"schema"`
}

var swaggerPathParamPattern = regexp.MustCompile(`\{([^}]+)\}`)

// ApplySwagger enriches actions with summaries and request schemas from the
// generated swagger document, so describe_capability tells the model what an
// action does and which body fields are required.
func (r *ActionRegistry) ApplySwagger(doc []byte) error {
	var parsed swaggerDocument
	if err := json.Unmarshal(doc, &parsed); err != nil {
		return err
	}
	r.operations = make(map[string]swaggerOperation)
	r.definitions = parsed.Definitions
	for path, methods := range parsed.Paths {
		echoPath := parsed.BasePath + swaggerPathParamPattern.ReplaceAllString(path, ":$1")
		for method, operation := range methods {
			r.operations[strings.ToUpper(method)+" "+echoPath] = operation
		}
	}
	for i := range r.actions {
		action := &r.actions[i]
		operation, ok := r.operations[action.Method+" "+action.Path]
		if !ok {
			continue
		}
		action.Summary = operation.Summary
		r.byID[action.ID] = *action
	}
	return nil
}

func (r *ActionRegistry) Describe(id string) (ActionDescription, bool) {
	action, ok := r.byID[id]
	if !ok {
		return ActionDescription{}, false
	}
	description := ActionDescription{ActionDefinition: action}
	if action.ID == createContactActionID {
		description.Hint = "Prefer the create_contact tool, which checks for existing contacts first. This action requires confirm=true."
	} else if action.RequiresConfirm {
		description.Hint = "Destructive action: ask the user first, then call execute_action with confirm=true."
	}
	operation, ok := r.operations[action.Method+" "+action.Path]
	if !ok {
		return description, true
	}
	if operation.Description != "" {
		description.Description = operation.Description
	}
	for _, param := range operation.Parameters {
		switch param.In {
		case "query":
			description.QueryParams = append(description.QueryParams, ActionParameter{Name: param.Name, Type: param.Type, Required: param.Required, Description: param.Description})
		case "body":
			description.RequestBody = r.resolveSchema(param.Schema, 0)
			if required, ok := description.RequestBody["required"].([]interface{}); ok {
				for _, field := range required {
					if name, ok := field.(string); ok {
						description.RequiredFields = append(description.RequiredFields, name)
					}
				}
			}
		}
	}
	return description, true
}

// maxSchemaDepth bounds $ref expansion so self-referencing DTOs cannot recurse forever.
const maxSchemaDepth = 4

func (r *ActionRegistry) resolveSchema(schema map[string]interface{}, depth int) map[string]interface{} {
	if schema == nil {
		return nil
	}
	if ref, ok := schema["$ref"].(string); ok {
		definition := r.definitions[strings.TrimPrefix(ref, "#/definitions/")]
		if definition == nil || depth >= maxSchemaDepth {
			return map[string]interface{}{"$ref": ref}
		}
		return r.resolveSchema(definition, depth+1)
	}
	resolved := make(map[string]interface{}, len(schema))
	for key, value := range schema {
		switch key {
		case "properties":
			properties, _ := value.(map[string]interface{})
			resolvedProperties := make(map[string]interface{}, len(properties))
			for name, property := range properties {
				propertySchema, _ := property.(map[string]interface{})
				resolvedProperties[name] = r.resolveSchema(propertySchema, depth+1)
			}
			resolved[key] = resolvedProperties
		case "items":
			itemSchema, _ := value.(map[string]interface{})
			resolved[key] = r.resolveSchema(itemSchema, depth+1)
		default:
			resolved[key] = value
		}
	}
	return resolved
}

func (r *ActionRegistry) All() []ActionDefinition {
	result := make([]ActionDefinition, len(r.actions))
	copy(result, r.actions)
	return result
}

func (r *ActionRegistry) Get(id string) (ActionDefinition, bool) {
	action, ok := r.byID[id]
	return action, ok
}

func (r *ActionRegistry) List(filter string, limit, offset int) ([]ActionDefinition, int) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	filter = strings.ToLower(strings.TrimSpace(filter))
	filtered := make([]ActionDefinition, 0, len(r.actions))
	for _, action := range r.actions {
		if filter == "" || strings.Contains(strings.ToLower(action.ID), filter) || strings.Contains(strings.ToLower(action.Path), filter) || strings.Contains(strings.ToLower(action.Method), filter) || strings.Contains(strings.ToLower(action.Summary), filter) {
			filtered = append(filtered, action)
		}
	}
	total := len(filtered)
	if offset >= total {
		return []ActionDefinition{}, total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return filtered[offset:end], total
}

func actionID(method, path string) string {
	parts := []string{strings.ToLower(method)}
	trimmed := strings.Trim(strings.TrimPrefix(path, "/api"), "/")
	if trimmed == "" {
		return strings.ToLower(method) + "_api_root"
	}
	for _, segment := range strings.Split(trimmed, "/") {
		if segment == "" {
			continue
		}
		if strings.HasPrefix(segment, ":") {
			parts = append(parts, "by", sanitizeIDSegment(strings.TrimPrefix(segment, ":")))
			continue
		}
		parts = append(parts, sanitizeIDSegment(segment))
	}
	return strings.Join(parts, "_")
}

var idSegmentPattern = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func sanitizeIDSegment(segment string) string {
	segment = idSegmentPattern.ReplaceAllString(segment, "_")
	segment = strings.Trim(segment, "_")
	if segment == "" {
		return "segment"
	}
	return strings.ToLower(segment)
}

func extractPathParams(path string) []string {
	var params []string
	for _, segment := range strings.Split(path, "/") {
		if strings.HasPrefix(segment, ":") {
			params = append(params, strings.TrimPrefix(segment, ":"))
		}
	}
	return params
}
