package rank_test

import (
	"log/slog"
	"os"
	"testing"

	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	// The DataForSEO client logs its fail-open location-probe warnings through the
	// package-global slog default (it takes no logger), so discard them here to keep
	// verbose test output free of WARN lines.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(testutil.RunMain(m))
}
