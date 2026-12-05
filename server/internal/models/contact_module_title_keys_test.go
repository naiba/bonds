package models

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"
)

// Issue #317: contact module display names live in one frontend map that both
// the contact page headings and the layout editor use. This keeps that map's
// keys identical to the registry so no module renders without a shared name.
func TestContactModuleTitleKeysMatchRegistry(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "web", "src", "pages", "contact", "modules", "contactModuleTitleKeys.ts"))
	if err != nil {
		t.Fatalf("read frontend module name map: %v", err)
	}
	block := regexp.MustCompile(`(?s)CONTACT_MODULE_TITLE_KEYS = \{(.*?)\n\}`).FindSubmatch(source)
	if block == nil {
		t.Fatal("CONTACT_MODULE_TITLE_KEYS map not found")
	}
	var frontendKeys []string
	for _, match := range regexp.MustCompile(`(?m)^\s+([a-z_]+): "[^"]+",$`).FindAllSubmatch(block[1], -1) {
		frontendKeys = append(frontendKeys, string(match[1]))
	}
	registryKeys := make([]string, 0, len(ContactModuleDefinitions))
	for _, definition := range ContactModuleDefinitions {
		registryKeys = append(registryKeys, definition.Key)
	}
	sort.Strings(frontendKeys)
	sort.Strings(registryKeys)
	if len(frontendKeys) != len(registryKeys) {
		t.Fatalf("frontend keys %v, registry keys %v", frontendKeys, registryKeys)
	}
	for index := range registryKeys {
		if frontendKeys[index] != registryKeys[index] {
			t.Fatalf("frontend keys %v, registry keys %v", frontendKeys, registryKeys)
		}
	}
}
