package delivery

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MichielDean/cistern/internal/cistern"
)

// fakeLister is a test double for DropletLister.
type fakeLister struct {
	items  []*cistern.Droplet
	err    error
	calls  int
	repo   string
	status string
}

func (f *fakeLister) List(repo, status string) ([]*cistern.Droplet, error) {
	f.calls++
	f.repo = repo
	f.status = status
	return f.items, f.err
}

func listerDroplet(id, repo, title, status, outcome string) *cistern.Droplet {
	return &cistern.Droplet{
		ID:      id,
		Repo:    repo,
		Title:   title,
		Status:  status,
		Outcome: outcome,
	}
}

func newExportTestHandler(t testing.TB, lister DropletLister) *Handler {
	h := newTestHandler(t, &fakeAdder{id: "ct-abc12"}, 100, 100)
	h.SetLister(lister)
	return h
}

func getExport(h *Handler, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestHandler_ExportCSV(t *testing.T) {
	lister := &fakeLister{items: []*cistern.Droplet{
		listerDroplet("ct-abc12", "org/repo", "fix widget", "open", ""),
		listerDroplet("ct-xyz89", "org/repo", "= danger = formula", "delivered", "pass"),
	}}
	h := newExportTestHandler(t, lister)

	w := getExport(h, exportPath)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if got := w.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Errorf("content-type = %q, want %q", got, "text/csv; charset=utf-8")
	}
	if !strings.Contains(w.Header().Get("Content-Disposition"), "droplets.csv") {
		t.Errorf("missing attachment disposition: %q", w.Header().Get("Content-Disposition"))
	}

	rows, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected header + 2 rows, got %d rows", len(rows))
	}
	if rows[0][0] != "id" {
		t.Errorf("header starts with %q, want \"id\"", rows[0][0])
	}
	if rows[2][2] != "'= danger = formula" {
		t.Errorf("formula-injection escaping missing: %q", rows[2][2])
	}
	if lister.calls != 1 {
		t.Errorf("lister called %d times, want 1", lister.calls)
	}
}

func TestHandler_ExportDefaultIsCSV(t *testing.T) {
	h := newExportTestHandler(t, &fakeLister{})
	w := getExport(h, exportPath)
	if got := w.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Errorf("content-type = %q, want csv default", got)
	}
}

func TestHandler_ExportJSON(t *testing.T) {
	lister := &fakeLister{items: []*cistern.Droplet{
		listerDroplet("ct-abc12", "org/repo", "fix widget", "open", ""),
	}}
	h := newExportTestHandler(t, lister)

	w := getExport(h, exportPath+"?format=json")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var items []*cistern.Droplet
	if err := json.NewDecoder(w.Body).Decode(&items); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if len(items) != 1 || items[0].ID != "ct-abc12" {
		t.Errorf("unexpected items: %+v", items)
	}
}

func TestHandler_ExportInvalidFormat(t *testing.T) {
	h := newExportTestHandler(t, &fakeLister{})
	w := getExport(h, exportPath+"?format=xml")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestHandler_ExportFilters(t *testing.T) {
	lister := &fakeLister{}
	h := newExportTestHandler(t, lister)

	w := getExport(h, exportPath+"?repo=org%2Frepo&status=open")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if lister.repo != "org/repo" {
		t.Errorf("repo arg = %q, want %q", lister.repo, "org/repo")
	}
	if lister.status != "open" {
		t.Errorf("status arg = %q, want %q", lister.status, "open")
	}
}

func TestHandler_ExportNoLister(t *testing.T) {
	h := newTestHandler(t, &fakeAdder{id: "ct-abc12"}, 100, 100)
	w := getExport(h, exportPath)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501, got %d", w.Code)
	}
}

func TestHandler_ExportNoAuth(t *testing.T) {
	h := newExportTestHandler(t, &fakeLister{})
	req := httptest.NewRequest(http.MethodGet, exportPath, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
}

func TestHandler_ExportRateLimited(t *testing.T) {
	lister := &fakeLister{}
	h := newTestHandler(t, &fakeAdder{id: "ct-abc12"}, 1, 1)
	h.SetLister(lister)

	// Consume the single token-budget slot; the next request is limited.
	first := getExport(h, exportPath)
	if first.Code != http.StatusOK {
		t.Fatalf("first request expected 200, got %d", first.Code)
	}
	second := getExport(h, exportPath)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second request expected 429, got %d", second.Code)
	}
	if second.Header().Get("Retry-After") == "" {
		t.Errorf("missing Retry-After header on 429")
	}
	if !strings.Contains(second.Body.String(), "rate limit exceeded") {
		t.Errorf("unexpected 429 body: %q", second.Body.String())
	}
	if lister.calls != 1 {
		t.Errorf("list called %d times on second request, want 0", lister.calls-1)
	}
}

func TestHandler_ExportListerError(t *testing.T) {
	h := newExportTestHandler(t, &fakeLister{err: errFakeList})
	w := getExport(h, exportPath)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", w.Code)
	}
}

var errFakeList = &fakeErr{"list failed"}

type fakeErr struct{ s string }

func (e *fakeErr) Error() string { return e.s }

func TestHandler_ExportJSONEmptyEncodesArray(t *testing.T) {
	h := newExportTestHandler(t, &fakeLister{}) // no items → nil slice
	w := getExport(h, exportPath+"?format=json")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if body := strings.TrimSpace(w.Body.String()); body != "[]" {
		t.Errorf("empty export body = %q, want []", body)
	}
}

func TestHandler_ExportCSVEmptyHasHeaderOnly(t *testing.T) {
	h := newExportTestHandler(t, &fakeLister{})
	w := getExport(h, exportPath)
	rows, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if len(rows) != 1 || rows[0][0] != "id" {
		t.Errorf("empty CSV = %v, want header row only", rows)
	}
}

func TestHandler_PostExportPathCreatesNothing(t *testing.T) {
	adder := &fakeAdder{id: "ct-abc12"}
	h := newTestHandler(t, adder, 100, 100)
	h.SetLister(&fakeLister{})

	req := httptest.NewRequest(http.MethodPost, exportPath, strings.NewReader(`{"title":"x","repo":"r"}`))
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("POST to export path: expected 404, got %d", w.Code)
	}
}

func TestHandler_ExportOtherPath405(t *testing.T) {
	h := newExportTestHandler(t, &fakeLister{})
	w := getExport(h, "/droplets")
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /droplets, got %d", w.Code)
	}
}

func TestHandler_ExportEscapesAllFields(t *testing.T) {
	d := listerDroplet("ct-abc12", "org/repo", "safe", "open", "")
	d.Assignee = "@attacker"
	d.Description = "\tcode"
	d.CurrentCataractae = "+cell"
	d.AssignedAqueduct = "-aqueduct"
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	d.CreatedAt = created
	d.UpdatedAt = created
	h := newExportTestHandler(t, &fakeLister{items: []*cistern.Droplet{d}})

	w := getExport(h, exportPath)
	rows, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	row := rows[1]
	want := map[string]string{
		"assignee":             "'@attacker",
		"description":          "'\tcode",
		"current_cataractae":   "'+cell",
		"assigned_aqueduct":    "'-aqueduct",
		"created_at":           created.Format(time.RFC3339),
		"last_reviewed_commit": "",
	}
	header := rows[0]
	for i, col := range header {
		if expect, ok := want[col]; ok && row[i] != expect {
			t.Errorf("column %s = %q, want %q", col, row[i], expect)
		}
	}
}
