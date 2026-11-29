package mcp

import (
	"net/http"
	"testing"

	"github.com/labstack/echo/v5"
)

func TestActionRegistryDiscoversAPIRoutesOnly(t *testing.T) {
	e := echo.New()
	e.GET("/api/vaults", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
	e.POST("/api/vaults/:vault_id/contacts", func(c *echo.Context) error { return c.NoContent(http.StatusCreated) })
	e.GET("/swagger/*", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
	e.POST("/mcp", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })

	registry := NewActionRegistry(e)
	actions := registry.All()
	if len(actions) != 2 {
		t.Fatalf("expected 2 API actions, got %d: %+v", len(actions), actions)
	}
	for _, action := range actions {
		if action.Method == echo.RouteNotFound {
			t.Fatalf("registry must skip Echo RouteNotFound entries, got %+v", action)
		}
	}
	if _, ok := registry.Get("get_vaults"); !ok {
		t.Fatal("expected get_vaults action")
	}
	action, ok := registry.Get("post_vaults_by_vault_id_contacts")
	if !ok {
		t.Fatal("expected post_vaults_by_vault_id_contacts action")
	}
	if len(action.PathParams) != 1 || action.PathParams[0] != "vault_id" {
		t.Fatalf("expected vault_id path param, got %+v", action.PathParams)
	}
	if action.ReadOnly {
		t.Fatal("POST action must not be marked read-only")
	}
}

func TestActionRegistryApplySwaggerDescribesRequestContract(t *testing.T) {
	e := echo.New()
	e.POST("/api/vaults/:vault_id/contacts/:contact_id/notes", func(c *echo.Context) error { return c.NoContent(http.StatusCreated) })
	e.DELETE("/api/vaults/:vault_id/contacts/:id", func(c *echo.Context) error { return c.NoContent(http.StatusNoContent) })
	registry := NewActionRegistry(e)
	doc := `{"basePath":"/api","paths":{"/vaults/{vault_id}/contacts/{contact_id}/notes":{"post":{"summary":"Create a note","parameters":[{"name":"request","in":"body","required":true,"schema":{"$ref":"#/definitions/dto.CreateNoteRequest"}}]}}},
"definitions":{"dto.CreateNoteRequest":{"type":"object","required":["body"],"properties":{"body":{"type":"string"},"parent":{"$ref":"#/definitions/dto.CreateNoteRequest"}}}}}`
	if err := registry.ApplySwagger([]byte(doc)); err != nil {
		t.Fatalf("ApplySwagger: %v", err)
	}
	described, ok := registry.Describe("post_vaults_by_vault_id_contacts_by_contact_id_notes")
	if !ok || described.Summary != "Create a note" || len(described.RequiredFields) != 1 || described.RequiredFields[0] != "body" {
		t.Fatalf("expected summary and required body field, got %+v", described)
	}
	if listed, _ := registry.List("create a note", 10, 0); len(listed) != 1 {
		t.Fatalf("List must match summaries, got %+v", listed)
	}
	deleteAction, _ := registry.Describe("delete_vaults_by_vault_id_contacts_by_id")
	if !deleteAction.RequiresConfirm || deleteAction.Hint == "" {
		t.Fatalf("DELETE actions must require confirmation, got %+v", deleteAction)
	}
	if err := registry.ApplySwagger([]byte("not json")); err == nil {
		t.Fatal("invalid swagger must return an error")
	}
}
