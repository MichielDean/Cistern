package delivery

import (
	"encoding/csv"
	"io"
	"strconv"
	"time"

	"github.com/MichielDean/cistern/internal/cistern"
)

// WriteDropletsCSV writes droplets as CSV to w, with a header row.
// Shared by `ct droplet export --format csv`, the dashboard export endpoint,
// and the ingestion API's GET /droplets/export.
func WriteDropletsCSV(w io.Writer, items []*cistern.Droplet) error {
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"id", "repo", "title", "description", "priority", "status", "assignee", "current_cataractae", "outcome", "assigned_aqueduct", "last_reviewed_commit", "created_at", "updated_at"})
	for _, item := range items {
		_ = cw.Write([]string{
			CSVEscapeCell(item.ID),
			CSVEscapeCell(item.Repo),
			CSVEscapeCell(item.Title),
			CSVEscapeCell(item.Description),
			strconv.Itoa(item.Priority),
			CSVEscapeCell(item.Status),
			CSVEscapeCell(item.Assignee),
			CSVEscapeCell(item.CurrentCataractae),
			CSVEscapeCell(item.Outcome),
			CSVEscapeCell(item.AssignedAqueduct),
			CSVEscapeCell(item.LastReviewedCommit),
			item.CreatedAt.Format(time.RFC3339),
			item.UpdatedAt.Format(time.RFC3339),
		})
	}
	cw.Flush()
	return cw.Error()
}

// CSVEscapeCell guards against CSV formula injection: spreadsheet apps treat a
// leading =, +, - or @ as a formula, so such cells are prefixed with a single
// quote to force text interpretation. Leading tab and carriage-return characters
// get the same treatment so injection-via-whitespace is also covered.
func CSVEscapeCell(cell string) string {
	if cell == "" {
		return ""
	}
	switch cell[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + cell
	}
	return cell
}

// ValidateExportFormat validates a requested export format ("json" or "csv").
// An empty value means csv — csv is the default encoding for the export endpoint.
func ValidateExportFormat(format string) (string, error) {
	if format == "" {
		return "csv", nil
	}
	if format != "json" && format != "csv" {
		return "", errInvalidFormat
	}
	return format, nil
}

type formatError string

func (e formatError) Error() string { return string(e) }

const errInvalidFormat = formatError("format must be json or csv")
