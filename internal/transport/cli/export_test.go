package cli

// WiringReport summarizes one composition root's reporting wiring for the
// external composition-root tests.
type WiringReport struct {
	Root string
	// SharedWidgetStore is true when the MCP tool deps, the reporting runtime
	// and the embed snapshot resolver all hold the same non-nil WidgetStore.
	SharedWidgetStore bool
	Dashboard         bool
	Reports           bool
	Templates         bool
	Embeds            bool
	// HTTPWired is true for `quasarank web` when the HTTP options carry exactly
	// the reporting runtime's four services.
	HTTPWired bool
}

// WithWiringObserver returns deps with an observer that receives every
// composition root's WiringReport.
func WithWiringObserver(deps Deps, observe func(WiringReport)) Deps {
	deps.wiringObserver = func(w compositionWiring) { observe(w.report()) }
	return deps
}

func (w compositionWiring) report() WiringReport {
	r := w.reporting
	rep := WiringReport{
		Root:      w.root,
		Dashboard: r.dashboard != nil,
		Reports:   r.reports != nil,
		Templates: r.templates != nil,
		Embeds:    r.embeds != nil,
		SharedWidgetStore: r.widgets != nil && w.toolDeps.Widgets == r.widgets &&
			r.snapshots != nil && r.snapshots.widgets == r.widgets,
	}
	if h := w.http; h != nil {
		rep.HTTPWired = h.Dashboard != nil && h.Dashboard == r.dashboard &&
			h.Reports != nil && h.Reports == r.reports &&
			h.ReportTemplates != nil && h.ReportTemplates == r.templates &&
			h.Embeds != nil && h.Embeds == r.embeds
	}
	return rep
}
