package main

import (
	"io"

	"github.com/MichielDean/cistern/internal/cistern"
	"github.com/MichielDean/cistern/internal/delivery"
)

// writeDropletsCSV writes droplets as CSV to w, with a header row.
// Shared by `ct droplet export --format csv` and the dashboard export endpoint.
// The implementation lives in internal/delivery so the ingestion API's
// GET /droplets/export shares the same encoding.
func writeDropletsCSV(w io.Writer, items []*cistern.Droplet) error {
	return delivery.WriteDropletsCSV(w, items)
}

// csvEscapeCell guards against CSV formula injection. The implementation
// lives in internal/delivery so all export surfaces share one escaping rule.
func csvEscapeCell(cell string) string {
	return delivery.CSVEscapeCell(cell)
}

// dropletsExportFormat validates a requested export format ("json" or "csv").
func dropletsExportFormat(format string) (string, error) {
	return delivery.ValidateExportFormat(format)
}
