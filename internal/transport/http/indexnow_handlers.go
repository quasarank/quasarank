package httpserver

import (
	"net/http"
	"time"

	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

// D23 write deadlines: one 10s key-file probe plus 5s, and the 90s submit
// budget plus 5s.
const (
	indexNowVerifyWriteDeadline = 15 * time.Second
	indexNowSubmitWriteDeadline = 95 * time.Second
)

// indexNowSubmitBodyLimit is the dedicated submit decoder limit (10 MiB), so a
// valid 10,000-URL batch never hits the 1 MiB default.
const indexNowSubmitBodyLimit = mcptransport.MaxHTTPMCPBodyBytes

type indexNowKeyResponse struct {
	Domain string  `json:"domain"`
	Key    *string `json:"key"`
}

type indexNowSubmitRequest struct {
	URLs []string `json:"urls"`
}

// handleGetIndexNowKey returns {domain, key} without writing; key is null when
// the project has none yet (D21).
func (s *Server) handleGetIndexNowKey(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	info, err := s.indexNow.GetKey(r.Context(), projectID)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, indexNowKeyResponse{Domain: info.Domain, Key: info.Key})
}

// handleEnsureIndexNowKey creates the project key on first use and returns
// {domain, key, created}. An empty body or {} is accepted.
func (s *Server) handleEnsureIndexNowKey(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	if err := decodeJSONBody(w, r, nil); err != nil {
		return
	}
	info, err := s.indexNow.EnsureKey(r.Context(), projectID)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, info)
}

// handleVerifyIndexNow checks the key file on the project's hosts. A project
// without a key is a VALIDATION_ERROR: key creation is the POST key route.
func (s *Server) handleVerifyIndexNow(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	s.extendWriteDeadline(w, r, indexNowVerifyWriteDeadline)
	res, err := s.indexNow.VerifyProject(r.Context(), projectID)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleSubmitIndexNow submits 1..10,000 URLs through the engine cascade,
// decoding the body with the dedicated 10 MiB limit.
func (s *Server) handleSubmitIndexNow(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req indexNowSubmitRequest
	if err := decodeJSONBodyWithLimit(w, r, &req, indexNowSubmitBodyLimit); err != nil {
		return
	}
	s.extendWriteDeadline(w, r, indexNowSubmitWriteDeadline)
	res, err := s.indexNow.Submit(r.Context(), projectID, req.URLs)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
