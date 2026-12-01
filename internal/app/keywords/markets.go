package keywords

import (
	"fmt"
	"slices"
	"strings"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// Provider identifies which commercial keyword data upstream serves a country market.
type Provider string

const (
	// ProviderLabs identifies the 94 countries served by DataForSEO Labs endpoints.
	ProviderLabs Provider = "labs"
	// ProviderGoogleAds identifies the 117 countries served by Google Ads keyword endpoints.
	ProviderGoogleAds Provider = "google_ads"
)

const (
	labsUnsupportedCountryMsg = "Domain analytics is not available for this country. Keyword research and rank tracking work; domain-level data is limited to DataForSEO Labs locations."
)

// CountryInfo describes one supported keyword research country market in the 211-country catalog.
type CountryInfo struct {
	Code            int      `json:"code"`
	Label           string   `json:"label"`
	ShortLabel      string   `json:"short_label"`
	ISOCountry      string   `json:"iso_country"`
	DefaultLanguage string   `json:"default_language"`
	Provider        Provider `json:"provider"`
	Languages       []string `json:"languages"`
}

// labsMultiLanguageLocations lists the exact 20 DataForSEO Labs markets that support
// more than one language code (Spec §4.1.3).
var labsMultiLanguageLocations = map[int][]string{
	2012: {"ar", "fr"},
	2056: {"de", "fr", "nl"},
	2124: {"en", "fr"},
	2196: {"el", "en"},
	2300: {"el", "en"},
	2344: {"en", "zh-TW"},
	2356: {"en", "hi"},
	2360: {"en", "id"},
	2376: {"ar", "he"},
	2458: {"en", "ms"},
	2504: {"ar", "fr"},
	2586: {"en", "ur"},
	2608: {"en", "tl"},
	2702: {"en", "zh-CN"},
	2756: {"de", "fr", "it"},
	2784: {"ar", "en"},
	2804: {"ru", "uk"},
	2818: {"ar", "en"},
	2840: {"en", "es"},
	2704: {"en", "vi"},
}

// adsLanguageAliases maps DataForSEO/BCP-47 language codes to Google Ads protocol codes.
var adsLanguageAliases = map[string]string{
	"nb":    "no",
	"he":    "iw",
	"zh-CN": "zh_CN",
	"zh-TW": "zh_TW",
}

// adsLanguageAllowlist is the exact 46-code allowlist accepted by Google Ads keyword endpoints.
var adsLanguageAllowlist = map[string]struct{}{
	"ar":    {},
	"bn":    {},
	"bg":    {},
	"ca":    {},
	"zh_CN": {},
	"zh_TW": {},
	"hr":    {},
	"cs":    {},
	"da":    {},
	"nl":    {},
	"en":    {},
	"et":    {},
	"fa":    {},
	"fi":    {},
	"fr":    {},
	"de":    {},
	"el":    {},
	"iw":    {},
	"hi":    {},
	"hu":    {},
	"is":    {},
	"id":    {},
	"it":    {},
	"ja":    {},
	"ko":    {},
	"lv":    {},
	"lt":    {},
	"ms":    {},
	"no":    {},
	"pl":    {},
	"pt":    {},
	"ro":    {},
	"ru":    {},
	"sr":    {},
	"sk":    {},
	"sl":    {},
	"es":    {},
	"sv":    {},
	"tl":    {},
	"ta":    {},
	"te":    {},
	"th":    {},
	"tr":    {},
	"uk":    {},
	"ur":    {},
	"vi":    {},
}

var (
	catalogMarkets  []CountryInfo
	marketByCode    map[int]projects.MarketOption
	marketByLabel   map[string]projects.MarketOption
	marketByCountry map[string]projects.MarketOption
)

func init() {
	all := projects.AllMarkets()
	catalogMarkets = make([]CountryInfo, len(all))
	marketByCode = make(map[int]projects.MarketOption, len(all))
	marketByLabel = make(map[string]projects.MarketOption, len(all))
	marketByCountry = make(map[string]projects.MarketOption, len(all)+1)

	for i, opt := range all {
		marketByCode[opt.LocationCode] = opt
		if lbl := strings.ToLower(strings.TrimSpace(opt.Label)); lbl != "" {
			marketByLabel[lbl] = opt
		}
		if cc := strings.ToUpper(strings.TrimSpace(opt.Country)); cc != "" {
			marketByCountry[cc] = opt
		}
		if sl := strings.ToUpper(strings.TrimSpace(opt.ShortLabel)); sl != "" {
			marketByCountry[sl] = opt
		}

		provider := ProviderLabs
		if opt.GoogleAdsOnly {
			provider = ProviderGoogleAds
		}
		catalogMarkets[i] = CountryInfo{
			Code:            opt.LocationCode,
			Label:           opt.Label,
			ShortLabel:      opt.ShortLabel,
			ISOCountry:      isoCountryForOption(opt),
			DefaultLanguage: opt.DefaultLanguage,
			Provider:        provider,
			Languages:       slices.Clone(opt.Languages),
		}
	}
}

func isoCountryForOption(opt projects.MarketOption) string {
	if strings.EqualFold(strings.TrimSpace(opt.ShortLabel), "UK") || strings.EqualFold(strings.TrimSpace(opt.Country), "UK") {
		return "gb"
	}
	if cc := strings.ToLower(strings.TrimSpace(opt.Country)); cc != "" {
		return cc
	}
	if sl := strings.ToLower(strings.TrimSpace(opt.ShortLabel)); sl != "" {
		return sl
	}
	return "us"
}

func isLabsLocation(locationCode int) bool {
	opt, ok := marketByCode[locationCode]
	return ok && !opt.GoogleAdsOnly
}

func isLanguageSupportedForLabs(opt projects.MarketOption, lang string) bool {
	if allowed, ok := labsMultiLanguageLocations[opt.LocationCode]; ok {
		return slices.Contains(allowed, lang)
	}
	return lang == opt.DefaultLanguage
}

// Markets returns a defensive copy of all 211 supported keyword research country markets,
// delegated directly from projects.AllMarkets().
func Markets() []CountryInfo {
	out := make([]CountryInfo, len(catalogMarkets))
	for i, item := range catalogMarkets {
		item.Languages = slices.Clone(item.Languages)
		out[i] = item
	}
	return out
}

// GetKeywordDataProvider returns ProviderGoogleAds for the 117 Google Ads-only countries
// and ProviderLabs for the 94 DataForSEO Labs countries as well as unknown location codes.
func GetKeywordDataProvider(locationCode int) Provider {
	if opt, ok := marketByCode[locationCode]; ok && opt.GoogleAdsOnly {
		return ProviderGoogleAds
	}
	return ProviderLabs
}

// GetISOCountryCode returns the lowercase ISO 3166-1 alpha-2 country code for locationCode,
// mapping 2826 ("UK") to "gb" and defaulting unknown codes to "us".
func GetISOCountryCode(locationCode int) string {
	opt, ok := marketByCode[locationCode]
	if !ok {
		return "us"
	}
	return isoCountryForOption(opt)
}

// GetDefaultLanguageCode returns the canonical default language code for locationCode,
// falling back to projects.DefaultLanguage ("en") when unrecognized.
func GetDefaultLanguageCode(locationCode int) string {
	if opt, ok := marketByCode[locationCode]; ok && opt.DefaultLanguage != "" {
		return opt.DefaultLanguage
	}
	return projects.DefaultLanguage
}

// ResolveMarket resolves an effective (locationCode, languageCode) pair from optional request
// overrides and project defaults. When reqLoc changes the country away from project.LocationCode
// and reqLang is omitted, languageCode snaps to GetDefaultLanguageCode(loc).
func ResolveMarket(reqLoc *int, reqLang *string, project projects.Project) (locationCode int, languageCode string) {
	projLoc := project.LocationCode
	if projLoc <= 0 {
		projLoc = projects.DefaultLocationCode
	}
	projLang := strings.TrimSpace(project.DefaultLanguage)

	if reqLoc != nil {
		locationCode = *reqLoc
	} else {
		locationCode = projLoc
	}

	if reqLang != nil && strings.TrimSpace(*reqLang) != "" {
		languageCode = strings.TrimSpace(*reqLang)
		return locationCode, languageCode
	}
	if locationCode == projLoc && projLang != "" {
		return locationCode, projLang
	}
	return locationCode, GetDefaultLanguageCode(locationCode)
}

// ResolveLabsMarket resolves an effective (locationCode, languageCode) pair for DataForSEO Labs
// endpoints. If the project's default market is not served by Labs, it substitutes (2840, "en")
// as the fallback base while keeping any explicit caller reqLoc untouched so invalid countries
// fail loudly during validation.
func ResolveLabsMarket(reqLoc *int, reqLang *string, project projects.Project) (locationCode int, languageCode string) {
	base := project
	projLoc := project.LocationCode
	if projLoc <= 0 {
		projLoc = projects.DefaultLocationCode
	}
	projLang := strings.TrimSpace(project.DefaultLanguage)

	if !isLabsLocation(projLoc) {
		base.LocationCode = projects.DefaultLocationCode
		base.DefaultLanguage = projects.DefaultLanguage
	} else {
		opt := marketByCode[projLoc]
		base.LocationCode = projLoc
		if projLang == "" || !projects.IsSupportedLanguageCode(projLang) || !isLanguageSupportedForLabs(opt, projLang) {
			base.DefaultLanguage = opt.DefaultLanguage
		} else {
			base.DefaultLanguage = projLang
		}
	}
	return ResolveMarket(reqLoc, reqLang, base)
}

// AssertLabsLocationCode verifies that locationCode is one of the 94 DataForSEO Labs markets.
func AssertLabsLocationCode(locationCode int) error {
	if isLabsLocation(locationCode) {
		return nil
	}
	return fmt.Errorf("%w: %s", domain.ErrValidation, labsUnsupportedCountryMsg)
}

// ResolveKeywordDataCountryCode resolves a sub-country location code (for example, a city code)
// back to its 211-country DataForSEO location_code using the trimmed last comma-delimited segment
// of locationName, matching MarketOption.Label case-insensitively with a fallback on Country and
// ShortLabel. Already-known country codes and unrecognized inputs pass through unchanged.
func ResolveKeywordDataCountryCode(locationCode int, locationName string) int {
	if _, ok := marketByCode[locationCode]; ok {
		return locationCode
	}
	trimmed := strings.TrimSpace(locationName)
	if trimmed == "" {
		return locationCode
	}
	lastSegment := trimmed
	if idx := strings.LastIndexByte(trimmed, ','); idx >= 0 {
		lastSegment = strings.TrimSpace(trimmed[idx+1:])
	}
	if lastSegment == "" {
		return locationCode
	}
	if opt, ok := marketByLabel[strings.ToLower(lastSegment)]; ok {
		return opt.LocationCode
	}
	if opt, ok := marketByCountry[strings.ToUpper(lastSegment)]; ok {
		return opt.LocationCode
	}
	return locationCode
}

// ResolveKeywordDataLanguage returns languageCode when supported for locationCode's provider,
// otherwise snaps to GetDefaultLanguageCode(locationCode) so automated metric backfills never
// fail with a charged Labs Invalid Field error.
func ResolveKeywordDataLanguage(locationCode int, languageCode string) string {
	lang := strings.TrimSpace(languageCode)
	opt, ok := marketByCode[locationCode]
	if !ok {
		if lang != "" {
			return lang
		}
		return projects.DefaultLanguage
	}
	if opt.GoogleAdsOnly {
		if lang != "" && projects.IsSupportedLanguageCode(lang) {
			return lang
		}
		return opt.DefaultLanguage
	}
	if lang != "" && projects.IsSupportedLanguageCode(lang) && isLanguageSupportedForLabs(opt, lang) {
		return lang
	}
	return opt.DefaultLanguage
}

// AssertLanguageForLocation validates that languageCode is a supported SERP language
// (case-sensitive against projects.IsSupportedLanguageCode) and is served by locationCode.
func AssertLanguageForLocation(locationCode int, languageCode string) error {
	lang := strings.TrimSpace(languageCode)
	if lang == "" {
		return fmt.Errorf("%w: language_code must not be empty", domain.ErrValidation)
	}
	if !projects.IsSupportedLanguageCode(lang) {
		return fmt.Errorf("%w: unsupported language_code %q", domain.ErrValidation, languageCode)
	}
	if locationCode <= 0 {
		return fmt.Errorf("%w: location_code must be positive, got %d", domain.ErrValidation, locationCode)
	}
	opt, ok := marketByCode[locationCode]
	if !ok {
		return fmt.Errorf("%w: unsupported location_code %d", domain.ErrValidation, locationCode)
	}
	if opt.GoogleAdsOnly {
		return nil
	}
	if !isLanguageSupportedForLabs(opt, lang) {
		return fmt.Errorf("%w: language %q is not supported for %s (%d)", domain.ErrValidation, lang, opt.Label, locationCode)
	}
	return nil
}

// AdsLanguageCode translates lang via Google Ads aliases (nb->no, he->iw, zh-CN->zh_CN,
// zh-TW->zh_TW) and returns a pointer to the canonical code when present in the 46-code
// Google Ads allowlist, or nil when unsupported so callers omit language_code cleanly.
func AdsLanguageCode(lang string) *string {
	code := strings.TrimSpace(lang)
	if code == "" {
		return nil
	}
	if mapped, ok := adsLanguageAliases[code]; ok {
		code = mapped
	}
	if _, ok := adsLanguageAllowlist[code]; ok {
		return &code
	}
	return nil
}

// NormalizeKeyword trims leading and trailing whitespace and lowercases raw.
func NormalizeKeyword(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}
