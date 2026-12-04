package cli

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
)

// Response caps of the production first-party guards. An injected
// Deps.ExternalNetGuard ignores them (D3); every client also bounds each
// request with its own context timeout.
const (
	googleOAuthMaxBodyBytes int64 = 1 << 20
	gscMaxBodyBytes         int64 = 32 << 20
	ga4MaxBodyBytes         int64 = 32 << 20
)

// FirstPartyEndpoints overrides the Google OAuth, Search Console, GA4 and
// IndexNow endpoints (tests only, D2). A nil field keeps the production default.
type FirstPartyEndpoints struct {
	GoogleOAuth           *google.ClientOptions
	GSC                   *gsc.Endpoints
	GA4                   *ga4.Endpoints
	IndexNowEngines       []indexnow.Engine
	IndexNowKeyFileOrigin func(host string) string
}

type firstPartyRuntimeOptions struct {
	cfg       config.Config
	deps      Deps
	bundle    *db.Bundle
	cache     *filecache.Store
	masterKey []byte
	projects  *projects.Service
	registry  *provider.Registry
	logger    *slog.Logger
}

// firstPartyRuntime holds the Loop 3 first-party services shared by
// `quasarank web` and the DB-backed CLI commands. Every field is a non-nil
// concrete pointer.
type firstPartyRuntime struct {
	google        *google.Service
	gsc           *gsc.Service
	ga4           *ga4.Service
	opportunities *opportunities.Service
	indexnow      *indexnow.Service
	seeds         keywords.GSCSeedSource
}

// newFirstPartyRuntime wires the Google OAuth, Search Console, GA4, opportunity
// and IndexNow services. Each service gets its own outbound guard selected by
// the egress mode, the Google service owns one shared consent state store, and
// the opportunity service joins Search Console with the GA4 service and scores
// through the registry (A20-6).
func newFirstPartyRuntime(o firstPartyRuntimeOptions) (firstPartyRuntime, error) {
	googleEndpoints := google.DefaultClientOptions()
	gscEndpoints := gsc.DefaultEndpoints()
	ga4Endpoints := ga4.DefaultEndpoints()
	var engines []indexnow.Engine
	var keyFileOrigin func(string) string
	if ep := o.deps.FirstPartyEndpoints; ep != nil {
		if ep.GoogleOAuth != nil {
			googleEndpoints = *ep.GoogleOAuth
		}
		if ep.GSC != nil {
			gscEndpoints = *ep.GSC
		}
		if ep.GA4 != nil {
			ga4Endpoints = *ep.GA4
		}
		engines = ep.IndexNowEngines
		keyFileOrigin = ep.IndexNowKeyFileOrigin
	}

	googleNG, _ := buildOutboundNetGuard(o.cfg, o.deps.ExternalNetGuard,
		netguard.WithTimeout(google.DefaultClientOptions().Timeout),
		netguard.WithMaxBodyBytes(googleOAuthMaxBodyBytes),
	)
	gscNG, _ := buildOutboundNetGuard(o.cfg, o.deps.ExternalNetGuard,
		netguard.WithTimeout(gsc.DefaultEndpoints().Timeout),
		netguard.WithMaxBodyBytes(gscMaxBodyBytes),
	)
	ga4NG, _ := buildOutboundNetGuard(o.cfg, o.deps.ExternalNetGuard,
		netguard.WithTimeout(ga4.UpstreamTimeout),
		netguard.WithMaxBodyBytes(ga4MaxBodyBytes),
	)
	indexNowNG, _ := buildOutboundNetGuard(o.cfg, o.deps.ExternalNetGuard,
		netguard.WithTimeout(indexnow.SubmitTimeout),
		netguard.WithMaxBodyBytes(indexnow.KeyFileMaxBytes),
	)

	googleSvc := google.NewService(google.ServiceOptions{
		OAuth:     o.cfg.External.GoogleOAuth,
		MasterKey: o.masterKey,
		Store:     o.bundle.GoogleConnections,
		Projects:  o.projects,
		Cache:     o.cache,
		HTTP:      googleNG,
		Endpoints: googleEndpoints,
		States:    google.NewStateStore(time.Now),
		Logger:    o.logger,
	})
	gscSvc := gsc.NewService(gsc.ServiceOptions{
		Google:    googleSvc,
		Cache:     o.cache,
		HTTP:      gscNG,
		Endpoints: gscEndpoints,
		Logger:    o.logger,
	})
	ga4Svc := ga4.NewService(ga4.ServiceOptions{
		Repo:      o.bundle.GA4Connections,
		Google:    googleSvc,
		Projects:  o.projects,
		HTTP:      ga4NG,
		Cache:     o.cache,
		Endpoints: ga4Endpoints,
		Logger:    o.logger,
	})
	oppSvc, err := opportunities.NewService(gscSvc, ga4Svc, o.registry, o.cache, opportunities.WithLogger(o.logger))
	if err != nil {
		return firstPartyRuntime{}, fmt.Errorf("first-party runtime: %w", err)
	}
	return firstPartyRuntime{
		google:        googleSvc,
		gsc:           gscSvc,
		ga4:           ga4Svc,
		opportunities: oppSvc,
		indexnow: indexnow.NewService(indexnow.ServiceOptions{
			Keys:          o.bundle.IndexNowKeys,
			HTTP:          indexNowNG,
			Engines:       engines,
			KeyFileOrigin: keyFileOrigin,
			Logger:        o.logger,
		}),
		seeds: gsc.NewSeedSourceAdapter(gscSvc),
	}, nil
}
