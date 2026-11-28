package httpserver

import (
	"context"
	"net/http"
	"time"

	"github.com/quasarank/quasarank/internal/app/scrape"
)

const (
	// scrapeHandlerTimeout extends the per-request HTTP write deadline and context
	// timeout for multi-page scrape handlers beyond DefaultWriteTimeout (15s).
	scrapeHandlerTimeout = 90 * time.Second
)

type scrapeOnboardingResponse struct {
	RootURL        string               `json:"root_url"`
	Blocked        bool                 `json:"blocked"`
	DiscoveredURLs []string             `json:"discovered_urls"`
	Pages          []scrape.ScrapedPage `json:"pages"`
}

type scrapeMapLinksResponse struct {
	RootURL string   `json:"root_url"`
	Blocked bool     `json:"blocked"`
	URLs    []string `json:"urls"`
}

type scrapeReadPagesResponse struct {
	Blocked bool                 `json:"blocked"`
	Pages   []scrape.ScrapedPage `json:"pages"`
}

func (s *Server) handleScrapeOnboarding(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Target          string `json:"target"`
		MaxPages        int    `json:"max_pages"`
		AllowJSFallback bool   `json:"allow_js_fallback"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if req.MaxPages < 0 {
		writeJSONError(w, http.StatusBadRequest, "max_pages must be >= 0")
		return
	}

	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(scrapeHandlerTimeout))
	scrapeCtx, cancel := context.WithTimeout(r.Context(), scrapeHandlerTimeout)
	defer cancel()

	res, err := s.scraper.ScrapeOnboarding(scrapeCtx, req.Target, scrape.OnboardingOptions{
		MaxPages:              req.MaxPages,
		AllowJSRenderFallback: req.AllowJSFallback,
	})
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}

	discovered := res.DiscoveredURLs
	if discovered == nil {
		discovered = []string{}
	}
	pages := res.Pages
	if pages == nil {
		pages = []scrape.ScrapedPage{}
	}

	writeJSON(w, http.StatusOK, scrapeOnboardingResponse{
		RootURL:        res.RootURL,
		Blocked:        res.Blocked,
		DiscoveredURLs: discovered,
		Pages:          pages,
	})
}

func (s *Server) handleScrapeMapLinks(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Target string `json:"target"`
		Limit  int    `json:"limit"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if req.Limit < 0 {
		writeJSONError(w, http.StatusBadRequest, "limit must be >= 0")
		return
	}

	res, err := s.scraper.MapLinks(r.Context(), req.Target, req.Limit)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}

	urls := res.URLs
	if urls == nil {
		urls = []string{}
	}

	writeJSON(w, http.StatusOK, scrapeMapLinksResponse{
		RootURL: res.RootURL,
		Blocked: res.Blocked,
		URLs:    urls,
	})
}

func (s *Server) handleScrapeReadPages(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URLs            []string `json:"urls"`
		MaxPages        int      `json:"max_pages"`
		AllowJSFallback bool     `json:"allow_js_fallback"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if req.MaxPages < 0 {
		writeJSONError(w, http.StatusBadRequest, "max_pages must be >= 0")
		return
	}

	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(scrapeHandlerTimeout))
	scrapeCtx, cancel := context.WithTimeout(r.Context(), scrapeHandlerTimeout)
	defer cancel()

	res, err := s.scraper.ReadPages(scrapeCtx, req.URLs, scrape.ReadPagesOptions{
		MaxPages:              req.MaxPages,
		AllowJSRenderFallback: req.AllowJSFallback,
	})
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}

	pages := res.Pages
	if pages == nil {
		pages = []scrape.ScrapedPage{}
	}

	writeJSON(w, http.StatusOK, scrapeReadPagesResponse{
		Blocked: res.Blocked,
		Pages:   pages,
	})
}
