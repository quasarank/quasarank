package external

import (
	"context"
	"time"
)

// Test-only exports allowing package external_test to verify internal helpers without
// pulling postgres/sqlite into package external's test graph (avoiding test import cycles
// when internal/app/* packages import internal/infra/external).
var (
	IsPreTransmissionNetworkError = isPreTransmissionNetworkError
	IsOpenRouterHost              = isOpenRouterHost
	ClampSerpDepth                = clampSerpDepth
	SerpKeywordMultiplier         = serpKeywordMultiplier
	ExtendedPictographicTable     = extendedPictographicTable
)

const MaxLLMErrorDiagBytes = maxLLMErrorDiagBytes

func AdsLanguageCodesLen() int   { return len(adsLanguageCodes) }
func AdsLanguageAliasesLen() int { return len(adsLanguageAliases) }

func (c *DataForSEOClient) DoFreeForTest(
	ctx context.Context,
	path string,
	method string,
	body any,
	largeBody bool,
	operation string,
) (int, error) {
	res, err := c.doFree(ctx, path, method, body, largeBody, operation)
	return res.HTTPStatus, err
}

func (c *DataForSEOClient) SeedModelCacheForTest(engine AIModelEngine, names []string, expiresAt time.Time) {
	c.modelMu.Lock()
	c.modelCache[engine] = cachedModelCatalog{
		names:     append([]string(nil), names...),
		expiresAt: expiresAt,
	}
	c.modelMu.Unlock()
}

func (c *DataForSEOClient) SetModelValidatorForTest(fn func(ctx context.Context, engine, model string) error) {
	c.modelValidator = fn
}

func (c *LLMClient) SetSettingsForTest(sp SettingsProvider) {
	c.settings = sp
}
