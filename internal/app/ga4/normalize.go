package ga4

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"

	"github.com/quasarank/quasarank/internal/app/google"
)

// organicSearchFilter is the exact Spec 3.2 Organic Search dimension filter.
const organicSearchFilter = `{"filter":{"fieldName":"sessionDefaultChannelGroup","stringFilter":{"matchType":"EXACT","value":"Organic Search"}}}`

// OrganicSearchFilter returns a fresh copy of the Spec 3.2 Organic Search
// dimensionFilter JSON.
func OrganicSearchFilter() json.RawMessage {
	return json.RawMessage(organicSearchFilter)
}

// OrderBy orders a report by exactly one metric or one dimension.
type OrderBy struct {
	Metric    string `json:"metric,omitempty"`
	Dimension string `json:"dimension,omitempty"`
	Desc      bool   `json:"desc"`
}

// RunReportRequest is one Data API runReport call. Its MarshalJSON emits the
// GA4 camelCase wire body; it is not a REST shape.
type RunReportRequest struct {
	DateRange       DateRange
	Dimensions      []string
	Metrics         []string
	DimensionFilter json.RawMessage
	MetricFilter    json.RawMessage
	OrderBys        []OrderBy
	Limit           int
	Offset          int
}

type wireDateRange struct {
	StartDate string `json:"startDate"`
	EndDate   string `json:"endDate"`
}

type wireName struct {
	Name string `json:"name"`
}

type wireMetricOrder struct {
	MetricName string `json:"metricName"`
}

type wireDimensionOrder struct {
	DimensionName string `json:"dimensionName"`
}

type wireOrderBy struct {
	Metric    *wireMetricOrder    `json:"metric,omitempty"`
	Dimension *wireDimensionOrder `json:"dimension,omitempty"`
	Desc      bool                `json:"desc"`
}

type wireRunReportRequest struct {
	DateRanges          []wireDateRange `json:"dateRanges"`
	Dimensions          []wireName      `json:"dimensions,omitempty"`
	Metrics             []wireName      `json:"metrics"`
	DimensionFilter     json.RawMessage `json:"dimensionFilter,omitempty"`
	MetricFilter        json.RawMessage `json:"metricFilter,omitempty"`
	OrderBys            []wireOrderBy   `json:"orderBys,omitempty"`
	Limit               int             `json:"limit"`
	Offset              int             `json:"offset,omitempty"`
	KeepEmptyRows       bool            `json:"keepEmptyRows"`
	ReturnPropertyQuota bool            `json:"returnPropertyQuota"`
}

// MarshalJSON emits the GA4 runReport body (Spec 3.2). keepEmptyRows is always
// false and returnPropertyQuota always true. Empty dimensions, filters and
// orderBys and a zero offset are omitted. Limit must be positive: an omitted
// limit would silently fall back to GA4's 10,000-row default. Each OrderBy
// must name exactly one of Metric and Dimension.
func (r RunReportRequest) MarshalJSON() ([]byte, error) {
	if r.Limit <= 0 {
		return nil, errors.New("ga4: runReport limit must be positive")
	}
	w := wireRunReportRequest{
		DateRanges:          []wireDateRange{{StartDate: r.DateRange.StartDate, EndDate: r.DateRange.EndDate}},
		Dimensions:          wireNames(r.Dimensions),
		Metrics:             wireNames(r.Metrics),
		DimensionFilter:     r.DimensionFilter,
		MetricFilter:        r.MetricFilter,
		Limit:               r.Limit,
		Offset:              r.Offset,
		KeepEmptyRows:       false,
		ReturnPropertyQuota: true,
	}
	if w.Metrics == nil {
		w.Metrics = []wireName{}
	}
	for _, ob := range r.OrderBys {
		switch {
		case ob.Metric != "" && ob.Dimension == "":
			w.OrderBys = append(w.OrderBys, wireOrderBy{Metric: &wireMetricOrder{MetricName: ob.Metric}, Desc: ob.Desc})
		case ob.Dimension != "" && ob.Metric == "":
			w.OrderBys = append(w.OrderBys, wireOrderBy{Dimension: &wireDimensionOrder{DimensionName: ob.Dimension}, Desc: ob.Desc})
		default:
			return nil, errors.New("ga4: order by must name exactly one metric or dimension")
		}
	}
	return json.Marshal(w)
}

func wireNames(names []string) []wireName {
	if len(names) == 0 {
		return nil
	}
	out := make([]wireName, len(names))
	for i, n := range names {
		out[i] = wireName{Name: n}
	}
	return out
}

// Row is one normalized report row. Dimensions and Metrics are keyed by GA4 API
// names. A restricted metric is present with a nil value, so it marshals as
// JSON null and is never coerced to 0.
type Row struct {
	Dimensions map[string]string   `json:"dimensions"`
	Metrics    map[string]*float64 `json:"metrics"`
}

// SamplingMetadata is one GA4 samplingMetadatas entry. GA4 sends both counts as
// int64 strings; they are kept as text.
type SamplingMetadata struct {
	SamplesReadCount  string `json:"samples_read_count"`
	SamplingSpaceSize string `json:"sampling_space_size"`
}

// ReportMetadata is the Spec 3.2 report_metadata. HasLimitedData holds when
// any of DataLossFromOtherRow, SubjectToThresholding, Sampling or
// RestrictedMetrics does. RestrictedMetrics carries GA4 API metric names
// (keyEvents, sessionKeyEventRate, engagementRate), which the opportunity
// scorer matches on.
type ReportMetadata struct {
	DataLossFromOtherRow  bool               `json:"data_loss_from_other_row"`
	SubjectToThresholding bool               `json:"subject_to_thresholding"`
	Sampling              []SamplingMetadata `json:"sampling"`
	RestrictedMetrics     []string           `json:"restricted_metrics"`
	EmptyReason           string             `json:"empty_reason"`
	HasLimitedData        bool               `json:"has_limited_data"`
}

// limited reports whether m carries any data-limiting signal.
func (m ReportMetadata) limited() bool {
	return m.DataLossFromOtherRow || m.SubjectToThresholding || len(m.Sampling) > 0 || len(m.RestrictedMetrics) > 0
}

// MergeMetadata combines the metadata of several runReport calls behind one
// report: flags are ORed, sampling entries concatenated, restricted metrics
// unioned in first-seen order, and the first non-empty EmptyReason kept.
// Slices are never nil, so they marshal as [].
func MergeMetadata(ms ...ReportMetadata) ReportMetadata {
	out := ReportMetadata{Sampling: []SamplingMetadata{}, RestrictedMetrics: []string{}}
	for _, m := range ms {
		out.DataLossFromOtherRow = out.DataLossFromOtherRow || m.DataLossFromOtherRow
		out.SubjectToThresholding = out.SubjectToThresholding || m.SubjectToThresholding
		out.Sampling = append(out.Sampling, m.Sampling...)
		for _, name := range m.RestrictedMetrics {
			if !slices.Contains(out.RestrictedMetrics, name) {
				out.RestrictedMetrics = append(out.RestrictedMetrics, name)
			}
		}
		if out.EmptyReason == "" {
			out.EmptyReason = m.EmptyReason
		}
		out.HasLimitedData = out.HasLimitedData || m.HasLimitedData
	}
	out.HasLimitedData = out.HasLimitedData || out.limited()
	return out
}

// NormalizedReport is one validated runReport response. Quota is GA4's
// propertyQuota, byte for byte (null when absent).
type NormalizedReport struct {
	Rows          []Row           `json:"rows"`
	TotalRowCount int             `json:"total_row_count"`
	Metadata      ReportMetadata  `json:"report_metadata"`
	Quota         json.RawMessage `json:"quota"`
}

type rawHeader struct {
	Name string `json:"name"`
}

type rawValue struct {
	Value string `json:"value"`
}

type rawRow struct {
	DimensionValues []rawValue `json:"dimensionValues"`
	MetricValues    []rawValue `json:"metricValues"`
}

type rawSampling struct {
	SamplesReadCount  json.RawMessage `json:"samplesReadCount"`
	SamplingSpaceSize json.RawMessage `json:"samplingSpaceSize"`
}

type rawResponse struct {
	DimensionHeaders []rawHeader     `json:"dimensionHeaders"`
	MetricHeaders    []rawHeader     `json:"metricHeaders"`
	Rows             []rawRow        `json:"rows"`
	RowCount         int             `json:"rowCount"`
	PropertyQuota    json.RawMessage `json:"propertyQuota"`
	Metadata         struct {
		DataLossFromOtherRow      bool          `json:"dataLossFromOtherRow"`
		SubjectToThresholding     bool          `json:"subjectToThresholding"`
		EmptyReason               string        `json:"emptyReason"`
		SamplingMetadatas         []rawSampling `json:"samplingMetadatas"`
		SchemaRestrictionResponse struct {
			ActiveMetricRestrictions []struct {
				MetricName string `json:"metricName"`
			} `json:"activeMetricRestrictions"`
		} `json:"schemaRestrictionResponse"`
	} `json:"metadata"`
}

// NormalizeGA4Response validates and normalizes a runReport 2xx body against
// the request that produced it (Spec 3.2):
//   - A body with no headers and no rows is a valid empty report.
//   - Otherwise the returned dimension and metric headers must equal the
//     requested ones in order, and every row must carry one cell per header.
//   - Metric values parse as finite floats. A restricted metric
//     (schemaRestrictionResponse.activeMetricRestrictions) is nil in every row,
//     whatever GA4 sent, and is listed in RestrictedMetrics.
//   - An empty page with req.Offset < rowCount is a pagination anomaly.
//
// Every validation failure is a google.APIError wrapping
// domain.ErrMalformedResponse; upstream bytes are never echoed into it.
func NormalizeGA4Response(raw []byte, req RunReportRequest) (NormalizedReport, error) {
	var resp rawResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return NormalizedReport{}, malformedReport("runReport body is not the expected JSON shape")
	}
	if resp.RowCount < 0 {
		return NormalizedReport{}, malformedReport("runReport rowCount is negative")
	}

	md := ReportMetadata{
		DataLossFromOtherRow:  resp.Metadata.DataLossFromOtherRow,
		SubjectToThresholding: resp.Metadata.SubjectToThresholding,
		EmptyReason:           resp.Metadata.EmptyReason,
		Sampling:              make([]SamplingMetadata, 0, len(resp.Metadata.SamplingMetadatas)),
		RestrictedMetrics:     []string{},
	}
	for _, s := range resp.Metadata.SamplingMetadatas {
		read, ok1 := int64Text(s.SamplesReadCount)
		space, ok2 := int64Text(s.SamplingSpaceSize)
		if !ok1 || !ok2 {
			return NormalizedReport{}, malformedReport("runReport sampling metadata is not numeric")
		}
		md.Sampling = append(md.Sampling, SamplingMetadata{SamplesReadCount: read, SamplingSpaceSize: space})
	}
	restricted := make(map[string]bool)
	for _, r := range resp.Metadata.SchemaRestrictionResponse.ActiveMetricRestrictions {
		if r.MetricName != "" && !restricted[r.MetricName] {
			restricted[r.MetricName] = true
			md.RestrictedMetrics = append(md.RestrictedMetrics, r.MetricName)
		}
	}
	md.HasLimitedData = md.limited()

	out := NormalizedReport{
		Rows:          []Row{},
		TotalRowCount: resp.RowCount,
		Metadata:      md,
		Quota:         resp.PropertyQuota,
	}
	headerless := len(resp.DimensionHeaders) == 0 && len(resp.MetricHeaders) == 0 && len(resp.Rows) == 0
	if !headerless {
		if !headersEqual(resp.DimensionHeaders, req.Dimensions) || !headersEqual(resp.MetricHeaders, req.Metrics) {
			return NormalizedReport{}, malformedReport("runReport headers do not match the requested dimensions and metrics")
		}
		for _, rr := range resp.Rows {
			row, err := normalizeRow(rr, req, restricted)
			if err != nil {
				return NormalizedReport{}, err
			}
			out.Rows = append(out.Rows, row)
		}
	}
	if len(out.Rows) == 0 && req.Offset < out.TotalRowCount {
		return NormalizedReport{}, malformedReport("runReport returned an empty page before the end of the report")
	}
	return out, nil
}

func normalizeRow(rr rawRow, req RunReportRequest, restricted map[string]bool) (Row, error) {
	if len(rr.DimensionValues) != len(req.Dimensions) || len(rr.MetricValues) != len(req.Metrics) {
		return Row{}, malformedReport("runReport row cell count does not match its headers")
	}
	row := Row{
		Dimensions: make(map[string]string, len(req.Dimensions)),
		Metrics:    make(map[string]*float64, len(req.Metrics)),
	}
	for i, name := range req.Dimensions {
		row.Dimensions[name] = rr.DimensionValues[i].Value
	}
	for i, name := range req.Metrics {
		if restricted[name] {
			row.Metrics[name] = nil
			continue
		}
		v, err := strconv.ParseFloat(rr.MetricValues[i].Value, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return Row{}, malformedReport("runReport metric value is not a finite number")
		}
		row.Metrics[name] = &v
	}
	return row, nil
}

func headersEqual(got []rawHeader, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i, h := range got {
		if h.Name != want[i] {
			return false
		}
	}
	return true
}

// int64Text returns the decimal text of a GA4 int64 field, which GA4 sends as a
// JSON string but which is accepted as a JSON number too. An absent field is "".
func int64Text(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", true
	}
	s := string(raw)
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false
		}
	}
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		return "", false
	}
	return s, true
}

func malformedReport(msg string) error {
	return google.MalformedResponse(google.ResourceGA4Data, http.StatusOK, msg)
}
