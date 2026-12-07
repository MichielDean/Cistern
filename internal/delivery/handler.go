package delivery

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"

	"bytes"
	"github.com/MichielDean/cistern/internal/cistern"
)

// DropletAdder is the interface for persisting a new droplet.
type DropletAdder interface {
	Add(title, repo, description, externalRef string, priority int) (string, error)
}

// Handler is an http.Handler for the droplet ingestion endpoints:
//   - POST /droplets        — create a droplet
//   - GET  /droplets/export — export droplets as CSV (default) or JSON
//
// A Bearer token is required in the Authorization header; it is used as the
// per-token rate-limit key. IMPORTANT: the token is an opaque bucket key, not
// a secret credential, and no token whitelist is enforced — an export request
// with ANY "Authorization: Bearer x" header that has not exceeded its rate
// limit returns the full droplet database. Deploy this server on a trusted
// network only (loopback or behind an authenticated proxy), or gate it with
// real credential enforcement at the proxy. 401 responses here mean "missing
// Bearer header", not "authenticated".
type Handler struct {
	adder       DropletAdder
	lister      DropletLister
	limiter     *RateLimiter
	trustedNets []*net.IPNet
}

// DropletLister is the interface for reading droplets for export.
// cistern.Client satisfies it with its List method.
type DropletLister interface {
	List(repo, status string) ([]*cistern.Droplet, error)
}

// NewHandler returns a Handler that delegates droplet creation to adder and
// enforces limits via limiter. By default, loopback addresses (127.0.0.0/8
// and ::1/128) are trusted to forward proxy headers. Deploy behind a reverse
// proxy that strips X-Real-IP/X-Forwarded-For from untrusted sources.
// Export support (GET /droplets/export) is enabled by calling SetLister.
func NewHandler(adder DropletAdder, limiter *RateLimiter) *Handler {
	return &Handler{
		adder:       adder,
		limiter:     limiter,
		trustedNets: loopbackNets(),
	}
}

// SetLister enables the GET /droplets/export endpoint by supplying the
// droplet source. Without a lister, export requests return 501 Not Implemented.
func (h *Handler) SetLister(l DropletLister) {
	h.lister = l
}

// loopbackNets returns parsed CIDRs for IPv4 and IPv6 loopback ranges.
func loopbackNets() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{"127.0.0.0/8", "::1/128"} {
		_, n, _ := net.ParseCIDR(cidr)
		if n != nil {
			nets = append(nets, n)
		}
	}
	return nets
}

// maxBodyBytes is the maximum number of bytes accepted in a request body.
// Prevents unbounded memory consumption from large payloads.
const maxBodyBytes = 1 << 20 // 1 MiB

type addRequest struct {
	Title       string `json:"title"`
	Repo        string `json:"repo"`
	Description string `json:"description,omitempty"`
	ExternalRef string `json:"external_ref,omitempty"`
	Priority    int    `json:"priority,omitempty"`
}

type addResponse struct {
	ID string `json:"id"`
}

// ServeHTTP handles POST /droplets and GET /droplets/export. It returns:
//   - 401 Unauthorized  — missing or non-Bearer Authorization header
//   - 429 Too Many Requests — per-IP or per-token limit exceeded
//   - 400 Bad Request   — malformed JSON or missing required fields
//   - 500 Internal Server Error — storage failure
//   - 201 Created       — droplet accepted; body contains {"id":"..."}
//
// GET /droplets/export additionally returns:
//   - 400 Bad Request — invalid format/filter query parameters
//   - 501 Not Implemented — no lister was configured
//   - 200 OK — CSV (default) or JSON body of the matching droplets
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if r.URL.Path != exportPath {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.serveExport(w, r)
		return
	case http.MethodPost:
		if r.URL.Path != "/droplets" {
			http.NotFound(w, r)
			return
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token := bearerToken(r)
	if token == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	ip := realIP(r, h.trustedNets)
	if !h.limiter.Allow(ip, token) {
		w.Header().Set("Retry-After", strconv.Itoa(int(h.limiter.Window().Seconds())))
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var req addRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Title == "" {
		http.Error(w, "title is required", http.StatusBadRequest)
		return
	}
	if req.Repo == "" {
		http.Error(w, "repo is required", http.StatusBadRequest)
		return
	}

	id, err := h.adder.Add(req.Title, req.Repo, req.Description, req.ExternalRef, req.Priority)
	if err != nil {
		if errors.Is(err, cistern.ErrDuplicate) {
			// Surface the remote guard's own message (names the existing
			// droplet) instead of a generic 500.
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(addResponse{ID: id}) //nolint:errcheck
}

const exportPath = "/droplets/export"

// serveExport handles GET /droplets/export. Droplets are filtered by the
// optional query parameters ?repo= and ?status= and returned as CSV
// (the default encoding) or JSON via ?format=json. Same Bearer-token and
// rate-limit rules as POST /droplets apply.
func (h *Handler) serveExport(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r)
	if token == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	ip := realIP(r, h.trustedNets)
	if !h.limiter.Allow(ip, token) {
		w.Header().Set("Retry-After", strconv.Itoa(int(h.limiter.Window().Seconds())))
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	if h.lister == nil {
		http.Error(w, "export is not configured on this server", http.StatusNotImplemented)
		return
	}

	format, err := ValidateExportFormat(r.URL.Query().Get("format"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	repo := r.URL.Query().Get("repo")
	status := r.URL.Query().Get("status")

	items, err := h.lister.List(repo, status)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	switch format {
	case "json":
		if items == nil {
			items = []*cistern.Droplet{} // encode [], never null
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(items) //nolint:errcheck
	default:
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="droplets.csv"`)
		// Buffer the body so a write error surfaces before any bytes are sent,
		// keeping the status code trustworthy instead of corrupting a 200.
		var buf bytes.Buffer
		if err := WriteDropletsCSV(&buf, items); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if _, err := w.Write(buf.Bytes()); err != nil {
			// Headers and partial body may already be gone; nothing else to do.
			return
		}
	}
}

// bearerToken extracts the token from an "Authorization: Bearer <token>" header.
// Returns an empty string if the header is absent or uses a different scheme.
func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, prefix) {
		return ""
	}
	return strings.TrimPrefix(auth, prefix)
}

// realIP returns the client's IP address. Proxy headers (X-Real-IP,
// X-Forwarded-For) are only honoured when RemoteAddr belongs to a trusted
// proxy network; otherwise RemoteAddr is used directly. This prevents
// per-IP rate-limit bypass via spoofed proxy headers.
func realIP(r *http.Request, trusted []*net.IPNet) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if isTrustedProxy(net.ParseIP(host), trusted) {
		if ip := r.Header.Get("X-Real-IP"); ip != "" {
			return ip
		}
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			// X-Forwarded-For may be a comma-separated list; the leftmost is the client.
			return strings.TrimSpace(strings.SplitN(fwd, ",", 2)[0])
		}
	}
	return host
}

// isTrustedProxy reports whether ip is contained in any of the trusted networks.
func isTrustedProxy(ip net.IP, trusted []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, n := range trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
