package httpserver

import (
	"net/http"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
)

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	includeArchived, ok := parseBoolQuery(w, r, "include_archived", false)
	if !ok {
		return
	}
	ensureDefault, ok := parseBoolQuery(w, r, "ensure_default", true)
	if !ok {
		return
	}

	list, err := s.projects.List(r.Context(), includeArchived, ensureDefault)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	if list == nil {
		list = []projects.Project{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"projects": list,
	})
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var in projects.CreateProjectInput
	if err := decodeJSONBody(w, r, &in); err != nil {
		return
	}

	proj, err := s.projects.Create(r.Context(), in)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"project": proj,
	})
}

func (s *Server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	includeArchived, ok := parseBoolQuery(w, r, "include_archived", false)
	if !ok {
		return
	}

	proj, err := s.projects.Get(r.Context(), projectID, includeArchived)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": proj,
	})
}

func (s *Server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var patch projects.ProjectUpdate
	if err := decodeJSONBody(w, r, &patch); err != nil {
		return
	}

	proj, err := s.projects.Update(r.Context(), projectID, patch)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": proj,
	})
}

func (s *Server) handleArchiveProject(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	if err := decodeJSONBody(w, r, nil); err != nil {
		return
	}

	proj, err := s.projects.Archive(r.Context(), projectID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": proj,
	})
}

func (s *Server) handleRestoreProject(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	if err := decodeJSONBody(w, r, nil); err != nil {
		return
	}

	proj, err := s.projects.Restore(r.Context(), projectID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": proj,
	})
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	force, ok := parseBoolQuery(w, r, "force", false)
	if !ok {
		return
	}

	if err := s.projects.Delete(r.Context(), projectID, force); err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      projectID.String(),
	})
}

func (s *Server) handleSaveOnboarding(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var in projctx.OnboardingSaveInput
	if err := decodeJSONBody(w, r, &in); err != nil {
		return
	}

	proj, ctxVal, err := s.projectContext.SaveOnboarding(r.Context(), projectID, in, projctx.AuthorUser)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": proj,
		"context": ctxVal,
	})
}

type projectContextResponse struct {
	Context  projctx.ProjectContext `json:"context"`
	Markdown *string                `json:"markdown,omitempty"`
}

func (s *Server) handleGetProjectContext(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	includeMarkdown, ok := parseBoolQuery(w, r, "include_markdown", false)
	if !ok {
		return
	}

	ctxVal, err := s.projectContext.GetContext(r.Context(), projectID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}

	resp := projectContextResponse{Context: ctxVal}
	if includeMarkdown {
		md := projctx.RenderMarkdownDigest(ctxVal)
		resp.Markdown = &md
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePatchProjectContext(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var body struct {
		Updates []projctx.PatchOp `json:"updates"`
	}
	if err := decodeJSONBody(w, r, &body); err != nil {
		return
	}

	ctxVal, err := s.projectContext.Update(r.Context(), projectID, body.Updates, projctx.AuthorUser)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"context": ctxVal,
	})
}
