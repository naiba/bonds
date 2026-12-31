package search

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/analysis/lang/cjk"
	"github.com/blevesearch/bleve/v2/mapping"
	bleveSearch "github.com/blevesearch/bleve/v2/search"
	"github.com/blevesearch/bleve/v2/search/query"
)

type BleveEngine struct {
	rebuild   sync.RWMutex
	index     bleve.Index
	indexPath string
}

type bleveDocument struct {
	EntityType  string `json:"entity_type"`
	VaultID     string `json:"vault_id"`
	FirstName   string `json:"first_name,omitempty"`
	LastName    string `json:"last_name,omitempty"`
	Nickname    string `json:"nickname,omitempty"`
	JobPosition string `json:"job_position,omitempty"`
	ContactID   string `json:"contact_id,omitempty"`
	Title       string `json:"title,omitempty"`
	Body        string `json:"body,omitempty"`
}

func newIndexMapping() mapping.IndexMapping {
	indexMapping := bleve.NewIndexMapping()
	indexMapping.DefaultAnalyzer = cjk.AnalyzerName

	keywordFieldMapping := bleve.NewKeywordFieldMapping()

	defaultMapping := bleve.NewDocumentMapping()
	defaultMapping.AddFieldMappingsAt("entity_type", keywordFieldMapping)
	defaultMapping.AddFieldMappingsAt("vault_id", keywordFieldMapping)
	defaultMapping.AddFieldMappingsAt("contact_id", keywordFieldMapping)
	defaultMapping.AddFieldMappingsAt("first_name", bleve.NewTextFieldMapping())
	defaultMapping.AddFieldMappingsAt("last_name", bleve.NewTextFieldMapping())
	defaultMapping.AddFieldMappingsAt("nickname", bleve.NewTextFieldMapping())
	defaultMapping.AddFieldMappingsAt("job_position", bleve.NewTextFieldMapping())
	defaultMapping.AddFieldMappingsAt("title", bleve.NewTextFieldMapping())
	defaultMapping.AddFieldMappingsAt("body", bleve.NewTextFieldMapping())

	indexMapping.DefaultMapping = defaultMapping

	return indexMapping
}

func NewBleveEngine(indexPath string) (*BleveEngine, error) {
	var idx bleve.Index
	var err error

	if _, statErr := os.Stat(indexPath); os.IsNotExist(statErr) {
		idx, err = bleve.New(indexPath, newIndexMapping())
	} else {
		idx, err = bleve.Open(indexPath)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open/create bleve index: %w", err)
	}
	return &BleveEngine{index: idx, indexPath: indexPath}, nil
}

// The marker belongs to this index, not the database: replacing an
// index independently must also restore search for existing contacts.
const structuredNameKey = "bonds:visible-contacts-and-notes:v2"

func (e *BleveEngine) HasStructuredNames() (bool, error) {
	done, err := e.index.GetInternal([]byte(structuredNameKey))
	return len(done) != 0, err
}

func (e *BleveEngine) MarkStructuredNames() error {
	return e.index.SetInternal([]byte(structuredNameKey), []byte{1})
}

// RequireRefresh leaves the existing index readable. A later startup
// must finish both contact and note batches before marking it current.
func (e *BleveEngine) RequireRefresh() error {
	e.rebuild.RLock()
	defer e.rebuild.RUnlock()
	return e.index.DeleteInternal([]byte(structuredNameKey))
}

func (e *BleveEngine) IndexContact(id, vaultID, firstName, lastName, nickname, jobPosition string) error {
	doc := bleveDocument{
		EntityType:  "contact",
		VaultID:     vaultID,
		FirstName:   firstName,
		LastName:    lastName,
		Nickname:    nickname,
		JobPosition: jobPosition,
	}
	return e.index.Index("contact:"+id, doc)
}

func (e *BleveEngine) IndexNote(id string, vaultID, contactID, title, body string) error {
	doc := bleveDocument{
		EntityType: "note",
		VaultID:    vaultID,
		ContactID:  contactID,
		Title:      title,
		Body:       body,
	}
	return e.index.Index("note:"+id, doc)
}

func (e *BleveEngine) DeleteDocument(id string) error {
	return e.index.Delete(id)
}

// buildTextQuery creates a query that supports both exact word and prefix matching.
// For each token in the query, it creates a disjunction of MatchQuery (exact) and
// PrefixQuery (prefix), so "Ali" matches "Alice". Multiple tokens are AND-ed together.
func buildTextQuery(q string) query.Query {
	tokens := strings.Fields(strings.ToLower(q))
	if len(tokens) == 0 {
		return bleve.NewMatchNoneQuery()
	}

	perTokenQueries := make([]query.Query, 0, len(tokens))
	for _, token := range tokens {
		mq := bleve.NewMatchQuery(token)
		pq := bleve.NewPrefixQuery(token)
		perTokenQueries = append(perTokenQueries, bleve.NewDisjunctionQuery(mq, pq))
	}

	if len(perTokenQueries) == 1 {
		return perTokenQueries[0]
	}
	return bleve.NewConjunctionQuery(perTokenQueries...)
}

func (e *BleveEngine) Search(vaultID, query string, limit, offset int) (*SearchResponse, error) {
	return e.SearchVisible(vaultID, query, limit, offset, nil)
}

// SearchVisible filters both kinds of documents before ranking and paging.
// A nil list is unrestricted. An empty list has no eligible documents.
func (e *BleveEngine) SearchVisible(vaultID, text string, limit, offset int, ids []string) (*SearchResponse, error) {
	e.rebuild.RLock()
	defer e.rebuild.RUnlock()
	start := time.Now()
	// Bug #31 fix: Use both MatchQuery (exact word) and PrefixQuery (prefix/partial)
	// so that typing "Ali" matches "Alice", matching user expectations from SQL LIKE search.
	textQuery := buildTextQuery(text)
	vaultQuery := bleve.NewTermQuery(vaultID)
	vaultQuery.SetField("vault_id")
	var conjunction query.Query = bleve.NewConjunctionQuery(textQuery, vaultQuery)
	if ids != nil {
		if len(ids) == 0 {
			conjunction = bleve.NewMatchNoneQuery()
		} else {
			allowed := bleve.NewBooleanQuery()
			allowed.AddMust(conjunction)
			allowed.AddFilter(bleve.NewDocIDQuery(ids))
			conjunction = allowed
		}
	}

	searchRequest := bleve.NewSearchRequestOptions(conjunction, limit, offset, false)
	// Equal scores otherwise use segment order. An unchanged refresh or a
	// segment merge between pages can then repeat a hit and hide another.
	searchRequest.SortBy([]string{"-_score", "_id"})
	searchRequest.Highlight = bleve.NewHighlightWithStyle("html")
	searchRequest.Fields = []string{"entity_type", "vault_id", "first_name", "last_name", "nickname", "title", "body", "contact_id"}

	searchResult, err := e.index.Search(searchRequest)
	if err != nil {
		return nil, fmt.Errorf("search failed: %w", err)
	}

	var contacts, notes []SearchResult
	for _, hit := range searchResult.Hits {
		entityType := entityTypeFromHit(hit)
		id := stripIDPrefix(hit.ID)
		r := SearchResult{
			ID:         id,
			Type:       entityType,
			Name:       nameFromHit(hit),
			ContactID:  contactIDFromHit(hit),
			Score:      hit.Score,
			Highlights: fragmentsToMap(hit.Fragments),
		}
		switch entityType {
		case "contact":
			contacts = append(contacts, r)
		case "note":
			notes = append(notes, r)
		}
	}
	if contacts == nil {
		contacts = []SearchResult{}
	}
	if notes == nil {
		notes = []SearchResult{}
	}

	return &SearchResponse{
		Contacts: contacts,
		Notes:    notes,
		Total:    int(searchResult.Total),
		TookMs:   time.Since(start).Milliseconds(),
	}, nil
}

func (e *BleveEngine) Close() error {
	return e.index.Close()
}

func (e *BleveEngine) Rebuild() error {
	e.rebuild.Lock()
	defer e.rebuild.Unlock()
	if err := e.index.Close(); err != nil {
		return fmt.Errorf("failed to close bleve index: %w", err)
	}
	if err := os.RemoveAll(e.indexPath); err != nil {
		return fmt.Errorf("failed to remove bleve index directory: %w", err)
	}
	idx, err := bleve.New(e.indexPath, newIndexMapping())
	if err != nil {
		return fmt.Errorf("failed to recreate bleve index: %w", err)
	}
	e.index = idx
	return nil
}

func entityTypeFromHit(hit *bleveSearch.DocumentMatch) string {
	if hit.Fields != nil {
		if et, ok := hit.Fields["entity_type"].(string); ok {
			return et
		}
	}
	return ""
}

func stripIDPrefix(id string) string {
	if idx := strings.IndexByte(id, ':'); idx >= 0 {
		return id[idx+1:]
	}
	return id
}

func nameFromHit(hit *bleveSearch.DocumentMatch) string {
	if hit.Fields == nil {
		return ""
	}
	entityType, _ := hit.Fields["entity_type"].(string)
	if entityType == "contact" {
		first, _ := hit.Fields["first_name"].(string)
		last, _ := hit.Fields["last_name"].(string)
		name := strings.TrimSpace(first + " " + last)
		if name == "" {
			name, _ = hit.Fields["nickname"].(string)
		}
		return name
	}
	title, _ := hit.Fields["title"].(string)
	if strings.TrimSpace(title) != "" {
		return title
	}
	// Untitled notes still need an identifiable label in search results. Keep
	// the stored title empty and derive only a bounded display preview.
	body, _ := hit.Fields["body"].(string)
	preview := []rune(strings.Join(strings.Fields(body), " "))
	if len(preview) > 100 {
		return string(preview[:100]) + "…"
	}
	return string(preview)
}

func contactIDFromHit(hit *bleveSearch.DocumentMatch) string {
	if hit.Fields == nil {
		return ""
	}
	contactID, _ := hit.Fields["contact_id"].(string)
	return contactID
}

func fragmentsToMap(fragments bleveSearch.FieldFragmentMap) map[string][]string {
	if len(fragments) == 0 {
		return nil
	}
	result := make(map[string][]string, len(fragments))
	for k, v := range fragments {
		result[k] = v
	}
	return result
}
