package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
)

func TestCalendarDeletionPreflight(t *testing.T) {
	e := echo.New()
	e.Use(CORS())
	preflight := func(path, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodOptions, path, nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Access-Control-Request-Method", "DELETE")
		req.Header.Set("Access-Control-Request-Headers", "authorization, content-type, idempotency-key")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	contains := func(list, want string) bool {
		for item := range strings.SplitSeq(list, ",") {
			if strings.EqualFold(strings.TrimSpace(item), want) {
				return true
			}
		}
		return false
	}
	for _, resource := range []string{"dates", "reminders"} {
		path := "/api/vaults/garden/contacts/fern/" + resource + "/1"
		for _, origin := range []string{"http://localhost:5173", "http://localhost:3000"} {
			t.Run(resource+"/"+origin, func(t *testing.T) {
				rec := preflight(path, origin)
				h := rec.Header()
				if rec.Code != http.StatusNoContent || h.Get("Access-Control-Allow-Origin") != origin ||
					h.Get("Access-Control-Allow-Credentials") != "true" || !contains(h.Get("Access-Control-Allow-Methods"), "DELETE") {
					t.Fatalf("unexpected preflight: %d %v", rec.Code, h)
				}
				allowed := h.Get("Access-Control-Allow-Headers")
				for _, name := range []string{"authorization", "content-type", "idempotency-key"} {
					if !contains(allowed, name) {
						t.Errorf("browser cannot send %s with allowed headers %q", name, allowed)
					}
				}
				if contains(allowed, "*") || contains(allowed, "X-Unlisted") {
					t.Fatalf("unexpected header grant: %s", allowed)
				}
			})
		}
		for _, origin := range []string{"http://localhost:3001", ""} {
			if got := preflight(path, origin).Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("unexpected origin grant for %q: %q", origin, got)
			}
		}
	}
}
