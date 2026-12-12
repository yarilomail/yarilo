package director

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// The list names the director that answered, since each holds its own copy of
// the placements (#2822).
func TestTheDomainListNamesTheDirector(t *testing.T) {
	s := domainServer(t, "10.0.0.1", "10.0.0.2")
	place(s, "u1@one.test")
	rec := httptest.NewRecorder()
	s.apiDomainList(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/api/director/domains", nil))
	var body struct {
		Director string `json:"director"`
		Address  string `json:"address"`
		Domains  []struct {
			Domain  string `json:"domain"`
			Backend string `json:"backend"`
		} `json:"domains"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if body.Director == "" || body.Address == "" {
		t.Errorf("the answer does not name the director: %s", rec.Body)
	}
	if len(body.Domains) != 1 || body.Domains[0].Domain != "one.test" || body.Domains[0].Backend == "" {
		t.Errorf("domains = %+v, want one.test with its backend", body.Domains)
	}
}
