package ga4

import "github.com/quasarank/quasarank/internal/app/google"

// GA4 classifies every upstream failure through the single first-party
// classifier, google.ClassifyAPIResponse (cleanup D2), and names, builds and
// records errors through the shared google helpers (WithAPIName,
// MalformedResponse, RecordOutcomeBestEffort). This file only maps a GA4 API
// to its classifier resource.

// resource returns the classifier resource for api. Every Admin API call,
// accountSummaries included, uses ResourceGA4Property, never ResourceAccount (m1).
func (a API) resource() google.Resource {
	if a == APIData {
		return google.ResourceGA4Data
	}
	return google.ResourceGA4Property
}
