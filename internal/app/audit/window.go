package audit

import (
	"math"

	"github.com/quasarank/quasarank/internal/domain"
)

// CrawlWindowLimits bounds rolling fetch concurrency and in-flight HTML memory.
type CrawlWindowLimits struct {
	Initial     int
	Min         int
	Max         int
	BudgetBytes int64
}

var (
	// DesktopCrawlWindow is the default rolling concurrency window for local desktop crawls (Spec §4.4.2).
	DesktopCrawlWindow = CrawlWindowLimits{
		Initial:     4,
		Min:         1,
		Max:         8,
		BudgetBytes: 32 * 1024 * 1024,
	}

	// RetryCrawlWindow is the downgraded concurrency window when resuming a crashed chunk (Spec §4.4.2).
	RetryCrawlWindow = CrawlWindowLimits{
		Initial:     1,
		Min:         1,
		Max:         2,
		BudgetBytes: 8 * 1024 * 1024,
	}
)

const (
	slowResponseThresholdMs = 10_000
	fastResponseThresholdMs = 1_500
	minAssumedPageBytes     = 64 * 1024
	growthMinSample         = 25
	crawlWindowGrowStep     = 2
)

// CrawlBatchSample summarizes one crawled page for adaptive window sizing.
type CrawlBatchSample struct {
	FetchClass     domain.FetchClass
	RateLimited    bool
	ResponseTimeMs int
	HTMLBytes      int
}

// ClampCrawlWindow clamps size into [limits.Min, limits.Max].
func ClampCrawlWindow(size int, limits CrawlWindowLimits) int {
	if size < limits.Min {
		return limits.Min
	}
	if size > limits.Max {
		return limits.Max
	}
	return size
}

// AdjustCrawlWindow adapts the rolling concurrency window from the most recent
// persisted batch according to Spec §4.4.2: shrinks by half on trouble, grows
// by +2 on clean fast batches of >= 25 pages, and caps by the HTML byte budget.
func AdjustCrawlWindow(windowSize int, recent []CrawlBatchSample, limits CrawlWindowLimits) int {
	if len(recent) == 0 {
		return windowSize
	}

	troubled := 0
	for _, sample := range recent {
		if sample.FetchClass != domain.FetchClassOK ||
			sample.RateLimited ||
			sample.ResponseTimeMs >= slowResponseThresholdMs {
			troubled++
		}
	}

	next := windowSize
	if troubled*3 >= len(recent) {
		next = max(limits.Min, windowSize/2)
	} else {
		fast := 0
		for _, sample := range recent {
			if sample.FetchClass == domain.FetchClassOK &&
				sample.ResponseTimeMs <= fastResponseThresholdMs {
				fast++
			}
		}
		if troubled == 0 && fast*2 >= len(recent) && len(recent) >= growthMinSample {
			next = min(limits.Max, windowSize+crawlWindowGrowStep)
		}
	}

	var totalBytes int64
	for _, sample := range recent {
		if sample.HTMLBytes > 0 {
			totalBytes += int64(sample.HTMLBytes)
		}
	}
	avgPageBytes := float64(totalBytes) / float64(len(recent))
	if avgPageBytes < minAssumedPageBytes {
		avgPageBytes = minAssumedPageBytes
	}

	byteBound := limits.Min
	if limits.BudgetBytes > 0 {
		if b := int(math.Floor(float64(limits.BudgetBytes) / avgPageBytes)); b > byteBound {
			byteBound = b
		}
	}

	return min(next, byteBound)
}
