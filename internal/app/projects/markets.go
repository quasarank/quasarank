package projects

import (
	"fmt"
	"slices"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// DefaultCountry is the product-wide default ISO 3166-1 alpha-2 country code.
	DefaultCountry = "US"
	// DefaultLocationCode is the product-wide default DataForSEO location_code (United States).
	DefaultLocationCode = 2840
	// DefaultLanguage is the product-wide default DataForSEO language_code.
	DefaultLanguage = "en"
)

// MarketOption represents a supported country/location market ported from OpenSEO.
type MarketOption struct {
	Country         string   `json:"country"`
	ShortLabel      string   `json:"short_label"`
	Label           string   `json:"label"`
	LocationCode    int      `json:"location_code"`
	DefaultLanguage string   `json:"default_language"`
	Languages       []string `json:"languages"`
	GoogleAdsOnly   bool     `json:"google_ads_only"`
}

// LanguageOption represents one supported DataForSEO SERP language entry.
type LanguageOption struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// MarketDefaults provides fallback market values when resolving partial updates.
type MarketDefaults struct {
	Country      string
	LocationCode int
	Language     string
}

// isoCountryOverrides maps display short labels that diverge from ISO 3166-1 alpha-2.
var isoCountryOverrides = map[string]string{
	"UK": "GB",
}

var serpLanguageOptions = []LanguageOption{
	{Code: "af", Label: "Afrikaans"},
	{Code: "ak", Label: "Akan"},
	{Code: "sq", Label: "Albanian"},
	{Code: "am", Label: "Amharic"},
	{Code: "ar", Label: "Arabic"},
	{Code: "hy", Label: "Armenian"},
	{Code: "az", Label: "Azerbaijani"},
	{Code: "ban", Label: "Balinese"},
	{Code: "eu", Label: "Basque"},
	{Code: "be", Label: "Belarusian"},
	{Code: "bn", Label: "Bengali"},
	{Code: "bs", Label: "Bosnian"},
	{Code: "bg", Label: "Bulgarian"},
	{Code: "my", Label: "Burmese"},
	{Code: "ca", Label: "Catalan"},
	{Code: "ceb", Label: "Cebuano"},
	{Code: "ny", Label: "Chichewa"},
	{Code: "zh-CN", Label: "Chinese (Simplified)"},
	{Code: "zh-TW", Label: "Chinese (Traditional)"},
	{Code: "hr", Label: "Croatian"},
	{Code: "cs", Label: "Czech"},
	{Code: "da", Label: "Danish"},
	{Code: "nl", Label: "Dutch"},
	{Code: "en", Label: "English"},
	{Code: "et", Label: "Estonian"},
	{Code: "ee", Label: "Ewe"},
	{Code: "fo", Label: "Faroese"},
	{Code: "fa", Label: "Farsi"},
	{Code: "fil", Label: "Filipino"},
	{Code: "fi", Label: "Finnish"},
	{Code: "fr", Label: "French"},
	{Code: "fy", Label: "Frisian"},
	{Code: "gaa", Label: "Ga"},
	{Code: "gl", Label: "Galician"},
	{Code: "lg", Label: "Ganda"},
	{Code: "ka", Label: "Georgian"},
	{Code: "de", Label: "German"},
	{Code: "el", Label: "Greek"},
	{Code: "gu", Label: "Gujarati"},
	{Code: "ht", Label: "Haitian"},
	{Code: "ha", Label: "Hausa"},
	{Code: "he", Label: "Hebrew"},
	{Code: "hi", Label: "Hindi"},
	{Code: "hu", Label: "Hungarian"},
	{Code: "is", Label: "Icelandic"},
	{Code: "bem", Label: "IciBemba"},
	{Code: "ig", Label: "Igbo"},
	{Code: "id", Label: "Indonesian"},
	{Code: "ga", Label: "Irish"},
	{Code: "it", Label: "Italian"},
	{Code: "ja", Label: "Japanese"},
	{Code: "kn", Label: "Kannada"},
	{Code: "kk", Label: "Kazakh"},
	{Code: "km", Label: "Khmer"},
	{Code: "rw", Label: "Kinyarwanda"},
	{Code: "rn", Label: "Kirundi"},
	{Code: "kg", Label: "Kongo"},
	{Code: "ko", Label: "Korean"},
	{Code: "mfe", Label: "Kreol morisien"},
	{Code: "crs", Label: "Kreol Seselwa"},
	{Code: "kri", Label: "Krio"},
	{Code: "ckb", Label: "Kurdish"},
	{Code: "ky", Label: "Kyrgyz"},
	{Code: "lo", Label: "Lao"},
	{Code: "lv", Label: "Latvian"},
	{Code: "ln", Label: "Lingala"},
	{Code: "lt", Label: "Lithuanian"},
	{Code: "ach", Label: "Luo"},
	{Code: "mk", Label: "Macedonian"},
	{Code: "mg", Label: "Malagasy"},
	{Code: "ms", Label: "Malay"},
	{Code: "ml", Label: "Malayalam"},
	{Code: "mt", Label: "Maltese"},
	{Code: "mi", Label: "Maori"},
	{Code: "mr", Label: "Marathi"},
	{Code: "mn", Label: "Mongolian"},
	{Code: "ne", Label: "Nepali"},
	{Code: "nso", Label: "Northern Sotho"},
	{Code: "nb", Label: "Norwegian (Bokmål)"},
	{Code: "nyn", Label: "Nyankole"},
	{Code: "om", Label: "Oromo"},
	{Code: "ps", Label: "Pashto"},
	{Code: "pcm", Label: "Pidgin"},
	{Code: "pl", Label: "Polish"},
	{Code: "pt", Label: "Portuguese"},
	{Code: "pt-BR", Label: "Portuguese (Brazil)"},
	{Code: "pt-PT", Label: "Portuguese (Portugal)"},
	{Code: "pa", Label: "Punjabi"},
	{Code: "qu", Label: "Quechua"},
	{Code: "ro", Label: "Romanian"},
	{Code: "rm", Label: "Romansh"},
	{Code: "ru", Label: "Russian"},
	{Code: "sr", Label: "Serbian"},
	{Code: "sr-Latn", Label: "Serbian (Latin)"},
	{Code: "sr-ME", Label: "Serbian (Montenegro)"},
	{Code: "st", Label: "Sesotho"},
	{Code: "sn", Label: "Shona"},
	{Code: "loz", Label: "Silozi"},
	{Code: "sd", Label: "Sindhi"},
	{Code: "si", Label: "Sinhalese"},
	{Code: "sk", Label: "Slovak"},
	{Code: "sl", Label: "Slovenian"},
	{Code: "so", Label: "Somali"},
	{Code: "es", Label: "Spanish"},
	{Code: "es-419", Label: "Spanish (Latin America)"},
	{Code: "sw", Label: "Swahili"},
	{Code: "sv", Label: "Swedish"},
	{Code: "tl", Label: "Tagalog"},
	{Code: "tg", Label: "Tajik"},
	{Code: "ta", Label: "Tamil"},
	{Code: "te", Label: "Telugu"},
	{Code: "th", Label: "Thai"},
	{Code: "ti", Label: "Tigrinya"},
	{Code: "to", Label: "Tonga (Tonga Islands)"},
	{Code: "lua", Label: "Tshiluba"},
	{Code: "tn", Label: "Tswana"},
	{Code: "tum", Label: "Tumbuka"},
	{Code: "tr", Label: "Turkish"},
	{Code: "tk", Label: "Turkmen"},
	{Code: "uk", Label: "Ukrainian"},
	{Code: "ur", Label: "Urdu"},
	{Code: "uz", Label: "Uzbek"},
	{Code: "vi", Label: "Vietnamese"},
	{Code: "cy", Label: "Welsh"},
	{Code: "wo", Label: "Wolof"},
	{Code: "xh", Label: "Xhosa"},
	{Code: "yo", Label: "Yoruba"},
	{Code: "zu", Label: "Zulu"},
}

var multiLanguageLocations = map[int][]string{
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

var marketOptions = []MarketOption{
	{Country: "AF", ShortLabel: "AF", Label: "Afghanistan", LocationCode: 2004, DefaultLanguage: "fa", Languages: []string{"fa"}, GoogleAdsOnly: true},
	{Country: "AL", ShortLabel: "AL", Label: "Albania", LocationCode: 2008, DefaultLanguage: "sq", Languages: []string{"sq"}, GoogleAdsOnly: false},
	{Country: "DZ", ShortLabel: "DZ", Label: "Algeria", LocationCode: 2012, DefaultLanguage: "fr", Languages: []string{"ar", "fr"}, GoogleAdsOnly: false},
	{Country: "AS", ShortLabel: "AS", Label: "American Samoa", LocationCode: 2016, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "AD", ShortLabel: "AD", Label: "Andorra", LocationCode: 2020, DefaultLanguage: "ca", Languages: []string{"ca"}, GoogleAdsOnly: true},
	{Country: "AO", ShortLabel: "AO", Label: "Angola", LocationCode: 2024, DefaultLanguage: "pt", Languages: []string{"pt"}, GoogleAdsOnly: false},
	{Country: "AG", ShortLabel: "AG", Label: "Antigua and Barbuda", LocationCode: 2028, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "AR", ShortLabel: "AR", Label: "Argentina", LocationCode: 2032, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "AM", ShortLabel: "AM", Label: "Armenia", LocationCode: 2051, DefaultLanguage: "hy", Languages: []string{"hy"}, GoogleAdsOnly: false},
	{Country: "AU", ShortLabel: "AU", Label: "Australia", LocationCode: 2036, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "AT", ShortLabel: "AT", Label: "Austria", LocationCode: 2040, DefaultLanguage: "de", Languages: []string{"de"}, GoogleAdsOnly: false},
	{Country: "AZ", ShortLabel: "AZ", Label: "Azerbaijan", LocationCode: 2031, DefaultLanguage: "az", Languages: []string{"az"}, GoogleAdsOnly: false},
	{Country: "BS", ShortLabel: "BS", Label: "Bahamas", LocationCode: 2044, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "BH", ShortLabel: "BH", Label: "Bahrain", LocationCode: 2048, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: false},
	{Country: "BD", ShortLabel: "BD", Label: "Bangladesh", LocationCode: 2050, DefaultLanguage: "bn", Languages: []string{"bn"}, GoogleAdsOnly: false},
	{Country: "BB", ShortLabel: "BB", Label: "Barbados", LocationCode: 2052, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "BE", ShortLabel: "BE", Label: "Belgium", LocationCode: 2056, DefaultLanguage: "nl", Languages: []string{"de", "fr", "nl"}, GoogleAdsOnly: false},
	{Country: "BZ", ShortLabel: "BZ", Label: "Belize", LocationCode: 2084, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "BJ", ShortLabel: "BJ", Label: "Benin", LocationCode: 2204, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "BT", ShortLabel: "BT", Label: "Bhutan", LocationCode: 2064, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "BO", ShortLabel: "BO", Label: "Bolivia", LocationCode: 2068, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "BA", ShortLabel: "BA", Label: "Bosnia and Herzegovina", LocationCode: 2070, DefaultLanguage: "bs", Languages: []string{"bs"}, GoogleAdsOnly: false},
	{Country: "BW", ShortLabel: "BW", Label: "Botswana", LocationCode: 2072, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "BR", ShortLabel: "BR", Label: "Brazil", LocationCode: 2076, DefaultLanguage: "pt", Languages: []string{"pt"}, GoogleAdsOnly: false},
	{Country: "BN", ShortLabel: "BN", Label: "Brunei", LocationCode: 2096, DefaultLanguage: "ms", Languages: []string{"ms"}, GoogleAdsOnly: true},
	{Country: "BG", ShortLabel: "BG", Label: "Bulgaria", LocationCode: 2100, DefaultLanguage: "bg", Languages: []string{"bg"}, GoogleAdsOnly: false},
	{Country: "BF", ShortLabel: "BF", Label: "Burkina Faso", LocationCode: 2854, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: false},
	{Country: "BI", ShortLabel: "BI", Label: "Burundi", LocationCode: 2108, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "CV", ShortLabel: "CV", Label: "Cabo Verde", LocationCode: 2132, DefaultLanguage: "pt", Languages: []string{"pt"}, GoogleAdsOnly: true},
	{Country: "KH", ShortLabel: "KH", Label: "Cambodia", LocationCode: 2116, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "CM", ShortLabel: "CM", Label: "Cameroon", LocationCode: 2120, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: false},
	{Country: "CA", ShortLabel: "CA", Label: "Canada", LocationCode: 2124, DefaultLanguage: "en", Languages: []string{"en", "fr"}, GoogleAdsOnly: false},
	{Country: "BQ", ShortLabel: "BQ", Label: "Caribbean Netherlands", LocationCode: 2535, DefaultLanguage: "nl", Languages: []string{"nl"}, GoogleAdsOnly: true},
	{Country: "CF", ShortLabel: "CF", Label: "Central African Republic", LocationCode: 2140, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "TD", ShortLabel: "TD", Label: "Chad", LocationCode: 2148, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "CL", ShortLabel: "CL", Label: "Chile", LocationCode: 2152, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "CX", ShortLabel: "CX", Label: "Christmas Island", LocationCode: 2162, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "CC", ShortLabel: "CC", Label: "Cocos (Keeling) Islands", LocationCode: 2166, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "CO", ShortLabel: "CO", Label: "Colombia", LocationCode: 2170, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "KM", ShortLabel: "KM", Label: "Comoros", LocationCode: 2174, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "CK", ShortLabel: "CK", Label: "Cook Islands", LocationCode: 2184, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "CR", ShortLabel: "CR", Label: "Costa Rica", LocationCode: 2188, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "CI", ShortLabel: "CI", Label: "Cote d'Ivoire", LocationCode: 2384, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: false},
	{Country: "HR", ShortLabel: "HR", Label: "Croatia", LocationCode: 2191, DefaultLanguage: "hr", Languages: []string{"hr"}, GoogleAdsOnly: false},
	{Country: "CW", ShortLabel: "CW", Label: "Curacao", LocationCode: 2531, DefaultLanguage: "nl", Languages: []string{"nl"}, GoogleAdsOnly: true},
	{Country: "CY", ShortLabel: "CY", Label: "Cyprus", LocationCode: 2196, DefaultLanguage: "el", Languages: []string{"el", "en"}, GoogleAdsOnly: false},
	{Country: "CZ", ShortLabel: "CZ", Label: "Czechia", LocationCode: 2203, DefaultLanguage: "cs", Languages: []string{"cs"}, GoogleAdsOnly: false},
	{Country: "CD", ShortLabel: "CD", Label: "Democratic Republic of the Congo", LocationCode: 2180, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "DK", ShortLabel: "DK", Label: "Denmark", LocationCode: 2208, DefaultLanguage: "da", Languages: []string{"da"}, GoogleAdsOnly: false},
	{Country: "DJ", ShortLabel: "DJ", Label: "Djibouti", LocationCode: 2262, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "DM", ShortLabel: "DM", Label: "Dominica", LocationCode: 2212, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "DO", ShortLabel: "DO", Label: "Dominican Republic", LocationCode: 2214, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: true},
	{Country: "EC", ShortLabel: "EC", Label: "Ecuador", LocationCode: 2218, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "EG", ShortLabel: "EG", Label: "Egypt", LocationCode: 2818, DefaultLanguage: "ar", Languages: []string{"ar", "en"}, GoogleAdsOnly: false},
	{Country: "SV", ShortLabel: "SV", Label: "El Salvador", LocationCode: 2222, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "GQ", ShortLabel: "GQ", Label: "Equatorial Guinea", LocationCode: 2226, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: true},
	{Country: "ER", ShortLabel: "ER", Label: "Eritrea", LocationCode: 2232, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "EE", ShortLabel: "EE", Label: "Estonia", LocationCode: 2233, DefaultLanguage: "et", Languages: []string{"et"}, GoogleAdsOnly: false},
	{Country: "SZ", ShortLabel: "SZ", Label: "Eswatini", LocationCode: 2748, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "ET", ShortLabel: "ET", Label: "Ethiopia", LocationCode: 2231, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "FJ", ShortLabel: "FJ", Label: "Fiji", LocationCode: 2242, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "FI", ShortLabel: "FI", Label: "Finland", LocationCode: 2246, DefaultLanguage: "fi", Languages: []string{"fi"}, GoogleAdsOnly: false},
	{Country: "FR", ShortLabel: "FR", Label: "France", LocationCode: 2250, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: false},
	{Country: "PF", ShortLabel: "PF", Label: "French Polynesia", LocationCode: 2258, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "GA", ShortLabel: "GA", Label: "Gabon", LocationCode: 2266, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "GM", ShortLabel: "GM", Label: "Gambia", LocationCode: 2270, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "GE", ShortLabel: "GE", Label: "Georgia", LocationCode: 2268, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "DE", ShortLabel: "DE", Label: "Germany", LocationCode: 2276, DefaultLanguage: "de", Languages: []string{"de"}, GoogleAdsOnly: false},
	{Country: "GH", ShortLabel: "GH", Label: "Ghana", LocationCode: 2288, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "GR", ShortLabel: "GR", Label: "Greece", LocationCode: 2300, DefaultLanguage: "el", Languages: []string{"el", "en"}, GoogleAdsOnly: false},
	{Country: "GD", ShortLabel: "GD", Label: "Grenada", LocationCode: 2308, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "GU", ShortLabel: "GU", Label: "Guam", LocationCode: 2316, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "GT", ShortLabel: "GT", Label: "Guatemala", LocationCode: 2320, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "GG", ShortLabel: "GG", Label: "Guernsey", LocationCode: 2831, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "GN", ShortLabel: "GN", Label: "Guinea", LocationCode: 2324, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "GW", ShortLabel: "GW", Label: "Guinea-Bissau", LocationCode: 2624, DefaultLanguage: "pt", Languages: []string{"pt"}, GoogleAdsOnly: true},
	{Country: "GY", ShortLabel: "GY", Label: "Guyana", LocationCode: 2328, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "HT", ShortLabel: "HT", Label: "Haiti", LocationCode: 2332, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "HN", ShortLabel: "HN", Label: "Honduras", LocationCode: 2340, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: true},
	{Country: "HK", ShortLabel: "HK", Label: "Hong Kong", LocationCode: 2344, DefaultLanguage: "zh-TW", Languages: []string{"en", "zh-TW"}, GoogleAdsOnly: false},
	{Country: "HU", ShortLabel: "HU", Label: "Hungary", LocationCode: 2348, DefaultLanguage: "hu", Languages: []string{"hu"}, GoogleAdsOnly: false},
	{Country: "IS", ShortLabel: "IS", Label: "Iceland", LocationCode: 2352, DefaultLanguage: "is", Languages: []string{"is"}, GoogleAdsOnly: true},
	{Country: "IN", ShortLabel: "IN", Label: "India", LocationCode: 2356, DefaultLanguage: "en", Languages: []string{"en", "hi"}, GoogleAdsOnly: false},
	{Country: "ID", ShortLabel: "ID", Label: "Indonesia", LocationCode: 2360, DefaultLanguage: "id", Languages: []string{"en", "id"}, GoogleAdsOnly: false},
	{Country: "IQ", ShortLabel: "IQ", Label: "Iraq", LocationCode: 2368, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "IE", ShortLabel: "IE", Label: "Ireland", LocationCode: 2372, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "IM", ShortLabel: "IM", Label: "Isle of Man", LocationCode: 2833, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "IL", ShortLabel: "IL", Label: "Israel", LocationCode: 2376, DefaultLanguage: "he", Languages: []string{"ar", "he"}, GoogleAdsOnly: false},
	{Country: "IT", ShortLabel: "IT", Label: "Italy", LocationCode: 2380, DefaultLanguage: "it", Languages: []string{"it"}, GoogleAdsOnly: false},
	{Country: "JM", ShortLabel: "JM", Label: "Jamaica", LocationCode: 2388, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "JP", ShortLabel: "JP", Label: "Japan", LocationCode: 2392, DefaultLanguage: "ja", Languages: []string{"ja"}, GoogleAdsOnly: false},
	{Country: "JE", ShortLabel: "JE", Label: "Jersey", LocationCode: 2832, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "JO", ShortLabel: "JO", Label: "Jordan", LocationCode: 2400, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: false},
	{Country: "KZ", ShortLabel: "KZ", Label: "Kazakhstan", LocationCode: 2398, DefaultLanguage: "ru", Languages: []string{"ru"}, GoogleAdsOnly: false},
	{Country: "KE", ShortLabel: "KE", Label: "Kenya", LocationCode: 2404, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "KI", ShortLabel: "KI", Label: "Kiribati", LocationCode: 2296, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "KW", ShortLabel: "KW", Label: "Kuwait", LocationCode: 2414, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "KG", ShortLabel: "KG", Label: "Kyrgyzstan", LocationCode: 2417, DefaultLanguage: "ru", Languages: []string{"ru"}, GoogleAdsOnly: true},
	{Country: "LA", ShortLabel: "LA", Label: "Laos", LocationCode: 2418, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "LV", ShortLabel: "LV", Label: "Latvia", LocationCode: 2428, DefaultLanguage: "lv", Languages: []string{"lv"}, GoogleAdsOnly: false},
	{Country: "LB", ShortLabel: "LB", Label: "Lebanon", LocationCode: 2422, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "LS", ShortLabel: "LS", Label: "Lesotho", LocationCode: 2426, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "LR", ShortLabel: "LR", Label: "Liberia", LocationCode: 2430, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "LY", ShortLabel: "LY", Label: "Libya", LocationCode: 2434, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "LI", ShortLabel: "LI", Label: "Liechtenstein", LocationCode: 2438, DefaultLanguage: "de", Languages: []string{"de"}, GoogleAdsOnly: true},
	{Country: "LT", ShortLabel: "LT", Label: "Lithuania", LocationCode: 2440, DefaultLanguage: "lt", Languages: []string{"lt"}, GoogleAdsOnly: false},
	{Country: "LU", ShortLabel: "LU", Label: "Luxembourg", LocationCode: 2442, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "MO", ShortLabel: "MO", Label: "Macao", LocationCode: 2446, DefaultLanguage: "zh-TW", Languages: []string{"zh-TW"}, GoogleAdsOnly: true},
	{Country: "MG", ShortLabel: "MG", Label: "Madagascar", LocationCode: 2450, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "MW", ShortLabel: "MW", Label: "Malawi", LocationCode: 2454, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "MY", ShortLabel: "MY", Label: "Malaysia", LocationCode: 2458, DefaultLanguage: "en", Languages: []string{"en", "ms"}, GoogleAdsOnly: false},
	{Country: "MV", ShortLabel: "MV", Label: "Maldives", LocationCode: 2462, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "ML", ShortLabel: "ML", Label: "Mali", LocationCode: 2466, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "MT", ShortLabel: "MT", Label: "Malta", LocationCode: 2470, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "MH", ShortLabel: "MH", Label: "Marshall Islands", LocationCode: 2584, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "MR", ShortLabel: "MR", Label: "Mauritania", LocationCode: 2478, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "MU", ShortLabel: "MU", Label: "Mauritius", LocationCode: 2480, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "MX", ShortLabel: "MX", Label: "Mexico", LocationCode: 2484, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "FM", ShortLabel: "FM", Label: "Micronesia", LocationCode: 2583, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "MD", ShortLabel: "MD", Label: "Moldova", LocationCode: 2498, DefaultLanguage: "ro", Languages: []string{"ro"}, GoogleAdsOnly: false},
	{Country: "MC", ShortLabel: "MC", Label: "Monaco", LocationCode: 2492, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: false},
	{Country: "MN", ShortLabel: "MN", Label: "Mongolia", LocationCode: 2496, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "ME", ShortLabel: "ME", Label: "Montenegro", LocationCode: 2499, DefaultLanguage: "sr", Languages: []string{"sr"}, GoogleAdsOnly: true},
	{Country: "MA", ShortLabel: "MA", Label: "Morocco", LocationCode: 2504, DefaultLanguage: "ar", Languages: []string{"ar", "fr"}, GoogleAdsOnly: false},
	{Country: "MZ", ShortLabel: "MZ", Label: "Mozambique", LocationCode: 2508, DefaultLanguage: "pt", Languages: []string{"pt"}, GoogleAdsOnly: true},
	{Country: "MM", ShortLabel: "MM", Label: "Myanmar (Burma)", LocationCode: 2104, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "NA", ShortLabel: "NA", Label: "Namibia", LocationCode: 2516, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "NR", ShortLabel: "NR", Label: "Nauru", LocationCode: 2520, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "NP", ShortLabel: "NP", Label: "Nepal", LocationCode: 2524, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "NL", ShortLabel: "NL", Label: "Netherlands", LocationCode: 2528, DefaultLanguage: "nl", Languages: []string{"nl"}, GoogleAdsOnly: false},
	{Country: "NC", ShortLabel: "NC", Label: "New Caledonia", LocationCode: 2540, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "NZ", ShortLabel: "NZ", Label: "New Zealand", LocationCode: 2554, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "NI", ShortLabel: "NI", Label: "Nicaragua", LocationCode: 2558, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "NE", ShortLabel: "NE", Label: "Niger", LocationCode: 2562, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "NG", ShortLabel: "NG", Label: "Nigeria", LocationCode: 2566, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "NU", ShortLabel: "NU", Label: "Niue", LocationCode: 2570, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "NF", ShortLabel: "NF", Label: "Norfolk Island", LocationCode: 2574, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "MK", ShortLabel: "MK", Label: "North Macedonia", LocationCode: 2807, DefaultLanguage: "mk", Languages: []string{"mk"}, GoogleAdsOnly: false},
	{Country: "MP", ShortLabel: "MP", Label: "Northern Mariana Islands", LocationCode: 2580, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "NO", ShortLabel: "NO", Label: "Norway", LocationCode: 2578, DefaultLanguage: "nb", Languages: []string{"nb"}, GoogleAdsOnly: false},
	{Country: "OM", ShortLabel: "OM", Label: "Oman", LocationCode: 2512, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "PK", ShortLabel: "PK", Label: "Pakistan", LocationCode: 2586, DefaultLanguage: "en", Languages: []string{"en", "ur"}, GoogleAdsOnly: false},
	{Country: "PW", ShortLabel: "PW", Label: "Palau", LocationCode: 2585, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "PS", ShortLabel: "PS", Label: "Palestine", LocationCode: 2275, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "PA", ShortLabel: "PA", Label: "Panama", LocationCode: 2591, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "PG", ShortLabel: "PG", Label: "Papua New Guinea", LocationCode: 2598, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "PY", ShortLabel: "PY", Label: "Paraguay", LocationCode: 2600, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "PE", ShortLabel: "PE", Label: "Peru", LocationCode: 2604, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "PH", ShortLabel: "PH", Label: "Philippines", LocationCode: 2608, DefaultLanguage: "en", Languages: []string{"en", "tl"}, GoogleAdsOnly: false},
	{Country: "PN", ShortLabel: "PN", Label: "Pitcairn Islands", LocationCode: 2612, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "PL", ShortLabel: "PL", Label: "Poland", LocationCode: 2616, DefaultLanguage: "pl", Languages: []string{"pl"}, GoogleAdsOnly: false},
	{Country: "PT", ShortLabel: "PT", Label: "Portugal", LocationCode: 2620, DefaultLanguage: "pt", Languages: []string{"pt"}, GoogleAdsOnly: false},
	{Country: "QA", ShortLabel: "QA", Label: "Qatar", LocationCode: 2634, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "CG", ShortLabel: "CG", Label: "Republic of the Congo", LocationCode: 2178, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "RO", ShortLabel: "RO", Label: "Romania", LocationCode: 2642, DefaultLanguage: "ro", Languages: []string{"ro"}, GoogleAdsOnly: false},
	{Country: "RW", ShortLabel: "RW", Label: "Rwanda", LocationCode: 2646, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "SH", ShortLabel: "SH", Label: "Saint Helena, Ascension and Tristan da Cunha", LocationCode: 2654, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "KN", ShortLabel: "KN", Label: "Saint Kitts and Nevis", LocationCode: 2659, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "LC", ShortLabel: "LC", Label: "Saint Lucia", LocationCode: 2662, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "MF", ShortLabel: "MF", Label: "Saint Martin", LocationCode: 2663, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "PM", ShortLabel: "PM", Label: "Saint Pierre and Miquelon", LocationCode: 2666, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "VC", ShortLabel: "VC", Label: "Saint Vincent and the Grenadines", LocationCode: 2670, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "WS", ShortLabel: "WS", Label: "Samoa", LocationCode: 2882, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "SM", ShortLabel: "SM", Label: "San Marino", LocationCode: 2674, DefaultLanguage: "it", Languages: []string{"it"}, GoogleAdsOnly: true},
	{Country: "ST", ShortLabel: "ST", Label: "Sao Tome and Principe", LocationCode: 2678, DefaultLanguage: "pt", Languages: []string{"pt"}, GoogleAdsOnly: true},
	{Country: "SA", ShortLabel: "SA", Label: "Saudi Arabia", LocationCode: 2682, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: false},
	{Country: "SN", ShortLabel: "SN", Label: "Senegal", LocationCode: 2686, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: false},
	{Country: "RS", ShortLabel: "RS", Label: "Serbia", LocationCode: 2688, DefaultLanguage: "sr", Languages: []string{"sr"}, GoogleAdsOnly: false},
	{Country: "SC", ShortLabel: "SC", Label: "Seychelles", LocationCode: 2690, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "SL", ShortLabel: "SL", Label: "Sierra Leone", LocationCode: 2694, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "SG", ShortLabel: "SG", Label: "Singapore", LocationCode: 2702, DefaultLanguage: "en", Languages: []string{"en", "zh-CN"}, GoogleAdsOnly: false},
	{Country: "SX", ShortLabel: "SX", Label: "Sint Maarten", LocationCode: 2534, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "SK", ShortLabel: "SK", Label: "Slovakia", LocationCode: 2703, DefaultLanguage: "sk", Languages: []string{"sk"}, GoogleAdsOnly: false},
	{Country: "SI", ShortLabel: "SI", Label: "Slovenia", LocationCode: 2705, DefaultLanguage: "sl", Languages: []string{"sl"}, GoogleAdsOnly: false},
	{Country: "SB", ShortLabel: "SB", Label: "Solomon Islands", LocationCode: 2090, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "SO", ShortLabel: "SO", Label: "Somalia", LocationCode: 2706, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "ZA", ShortLabel: "ZA", Label: "South Africa", LocationCode: 2710, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "KR", ShortLabel: "KR", Label: "South Korea", LocationCode: 2410, DefaultLanguage: "ko", Languages: []string{"ko"}, GoogleAdsOnly: false},
	{Country: "ES", ShortLabel: "ES", Label: "Spain", LocationCode: 2724, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "LK", ShortLabel: "LK", Label: "Sri Lanka", LocationCode: 2144, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "SR", ShortLabel: "SR", Label: "Suriname", LocationCode: 2740, DefaultLanguage: "nl", Languages: []string{"nl"}, GoogleAdsOnly: true},
	{Country: "SE", ShortLabel: "SE", Label: "Sweden", LocationCode: 2752, DefaultLanguage: "sv", Languages: []string{"sv"}, GoogleAdsOnly: false},
	{Country: "CH", ShortLabel: "CH", Label: "Switzerland", LocationCode: 2756, DefaultLanguage: "de", Languages: []string{"de", "fr", "it"}, GoogleAdsOnly: false},
	{Country: "TW", ShortLabel: "TW", Label: "Taiwan", LocationCode: 2158, DefaultLanguage: "zh-TW", Languages: []string{"zh-TW"}, GoogleAdsOnly: false},
	{Country: "TJ", ShortLabel: "TJ", Label: "Tajikistan", LocationCode: 2762, DefaultLanguage: "ru", Languages: []string{"ru"}, GoogleAdsOnly: true},
	{Country: "TZ", ShortLabel: "TZ", Label: "Tanzania", LocationCode: 2834, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "TH", ShortLabel: "TH", Label: "Thailand", LocationCode: 2764, DefaultLanguage: "th", Languages: []string{"th"}, GoogleAdsOnly: false},
	{Country: "TL", ShortLabel: "TL", Label: "Timor-Leste", LocationCode: 2626, DefaultLanguage: "pt", Languages: []string{"pt"}, GoogleAdsOnly: true},
	{Country: "TG", ShortLabel: "TG", Label: "Togo", LocationCode: 2768, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "TK", ShortLabel: "TK", Label: "Tokelau", LocationCode: 2772, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "TO", ShortLabel: "TO", Label: "Tonga", LocationCode: 2776, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "TT", ShortLabel: "TT", Label: "Trinidad and Tobago", LocationCode: 2780, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "TN", ShortLabel: "TN", Label: "Tunisia", LocationCode: 2788, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: false},
	{Country: "TR", ShortLabel: "TR", Label: "Turkiye", LocationCode: 2792, DefaultLanguage: "tr", Languages: []string{"tr"}, GoogleAdsOnly: false},
	{Country: "TM", ShortLabel: "TM", Label: "Turkmenistan", LocationCode: 2795, DefaultLanguage: "ru", Languages: []string{"ru"}, GoogleAdsOnly: true},
	{Country: "TV", ShortLabel: "TV", Label: "Tuvalu", LocationCode: 2798, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "UG", ShortLabel: "UG", Label: "Uganda", LocationCode: 2800, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "UA", ShortLabel: "UA", Label: "Ukraine", LocationCode: 2804, DefaultLanguage: "uk", Languages: []string{"ru", "uk"}, GoogleAdsOnly: false},
	{Country: "AE", ShortLabel: "AE", Label: "United Arab Emirates", LocationCode: 2784, DefaultLanguage: "en", Languages: []string{"ar", "en"}, GoogleAdsOnly: false},
	{Country: "GB", ShortLabel: "UK", Label: "United Kingdom", LocationCode: 2826, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: false},
	{Country: "US", ShortLabel: "US", Label: "United States", LocationCode: 2840, DefaultLanguage: "en", Languages: []string{"en", "es"}, GoogleAdsOnly: false},
	{Country: "UY", ShortLabel: "UY", Label: "Uruguay", LocationCode: 2858, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "UZ", ShortLabel: "UZ", Label: "Uzbekistan", LocationCode: 2860, DefaultLanguage: "ru", Languages: []string{"ru"}, GoogleAdsOnly: true},
	{Country: "VU", ShortLabel: "VU", Label: "Vanuatu", LocationCode: 2548, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "VA", ShortLabel: "VA", Label: "Vatican City", LocationCode: 2336, DefaultLanguage: "it", Languages: []string{"it"}, GoogleAdsOnly: true},
	{Country: "VE", ShortLabel: "VE", Label: "Venezuela", LocationCode: 2862, DefaultLanguage: "es", Languages: []string{"es"}, GoogleAdsOnly: false},
	{Country: "VN", ShortLabel: "VN", Label: "Vietnam", LocationCode: 2704, DefaultLanguage: "vi", Languages: []string{"en", "vi"}, GoogleAdsOnly: false},
	{Country: "WF", ShortLabel: "WF", Label: "Wallis and Futuna", LocationCode: 2876, DefaultLanguage: "fr", Languages: []string{"fr"}, GoogleAdsOnly: true},
	{Country: "YE", ShortLabel: "YE", Label: "Yemen", LocationCode: 2887, DefaultLanguage: "ar", Languages: []string{"ar"}, GoogleAdsOnly: true},
	{Country: "ZM", ShortLabel: "ZM", Label: "Zambia", LocationCode: 2894, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
	{Country: "ZW", ShortLabel: "ZW", Label: "Zimbabwe", LocationCode: 2716, DefaultLanguage: "en", Languages: []string{"en"}, GoogleAdsOnly: true},
}

var (
	marketByCountry      map[string]MarketOption
	marketByLocationCode map[int]MarketOption
	supportedLanguages   map[string]struct{}
)

func init() {
	marketByCountry = make(map[string]MarketOption, len(marketOptions))
	marketByLocationCode = make(map[int]MarketOption, len(marketOptions))
	for _, opt := range marketOptions {
		marketByCountry[opt.Country] = opt
		marketByLocationCode[opt.LocationCode] = opt
	}
	supportedLanguages = make(map[string]struct{}, len(serpLanguageOptions))
	for _, lang := range serpLanguageOptions {
		supportedLanguages[lang.Code] = struct{}{}
	}
}

// AllMarkets returns a defensive copy of all 211 supported market options.
func AllMarkets() []MarketOption {
	out := make([]MarketOption, len(marketOptions))
	for i, opt := range marketOptions {
		opt.Languages = slices.Clone(opt.Languages)
		out[i] = opt
	}
	return out
}

// AllLanguages returns a defensive copy of all supported SERP language options.
func AllLanguages() []LanguageOption {
	return slices.Clone(serpLanguageOptions)
}

// IsSupportedLanguageCode reports whether code is in SERP_LANGUAGE_OPTIONS (case-sensitive).
func IsSupportedLanguageCode(code string) bool {
	_, ok := supportedLanguages[code]
	return ok
}

// ResolveMarket validates and normalizes (default_country, location_code, default_language)
// against the static 211-country market table and SERP/Labs language rules.
//
// Country input is normalized case-insensitively with ISO overrides ("UK" -> "GB").
// Language input is strictly case-sensitive against SERP_LANGUAGE_OPTIONS and,
// for DataForSEO Labs countries, restricted to that location's supported languages.
func ResolveMarket(
	country *string,
	locationCode *int,
	language *string,
	fallback *MarketDefaults,
) (string, int, string, error) {
	var (
		hasCountry bool
		countryOpt MarketOption
		hasLoc     bool
		locOpt     MarketOption
	)

	if country != nil {
		normalizedCountry, err := normalizeCountryInput(*country)
		if err != nil {
			return "", 0, "", err
		}
		opt, ok := marketByCountry[normalizedCountry]
		if !ok {
			return "", 0, "", fmt.Errorf("%w: unsupported default_country %q", domain.ErrValidation, *country)
		}
		hasCountry = true
		countryOpt = opt
	}

	if locationCode != nil {
		if *locationCode <= 0 {
			return "", 0, "", fmt.Errorf("%w: location_code must be positive, got %d", domain.ErrValidation, *locationCode)
		}
		opt, ok := marketByLocationCode[*locationCode]
		if !ok {
			return "", 0, "", fmt.Errorf("%w: unsupported location_code %d", domain.ErrValidation, *locationCode)
		}
		hasLoc = true
		locOpt = opt
	}

	var fallbackOpt MarketOption
	hasFallback := false
	if fallback != nil && (fallback.LocationCode > 0 || strings.TrimSpace(fallback.Country) != "") {
		if fallback.LocationCode > 0 {
			opt, ok := marketByLocationCode[fallback.LocationCode]
			if !ok {
				return "", 0, "", fmt.Errorf("%w: unsupported fallback location_code %d", domain.ErrValidation, fallback.LocationCode)
			}
			fallbackOpt = opt
			hasFallback = true
		} else {
			normCountry, err := normalizeCountryInput(fallback.Country)
			if err != nil {
				return "", 0, "", err
			}
			opt, ok := marketByCountry[normCountry]
			if !ok {
				return "", 0, "", fmt.Errorf("%w: unsupported fallback default_country %q", domain.ErrValidation, fallback.Country)
			}
			fallbackOpt = opt
			hasFallback = true
		}
	}

	var resolvedOpt MarketOption
	switch {
	case hasCountry && hasLoc:
		if countryOpt.LocationCode != locOpt.LocationCode {
			return "", 0, "", fmt.Errorf(
				"%w: default_country %q (location_code %d) does not match location_code %d (%s)",
				domain.ErrValidation,
				countryOpt.Country,
				countryOpt.LocationCode,
				locOpt.LocationCode,
				locOpt.Country,
			)
		}
		resolvedOpt = countryOpt
	case hasCountry:
		resolvedOpt = countryOpt
	case hasLoc:
		resolvedOpt = locOpt
	case hasFallback:
		resolvedOpt = fallbackOpt
	default:
		resolvedOpt = marketByLocationCode[DefaultLocationCode]
	}

	var resolvedLang string
	if language != nil {
		lang := strings.TrimSpace(*language)
		if lang == "" {
			return "", 0, "", fmt.Errorf("%w: default_language must not be empty", domain.ErrValidation)
		}
		if _, ok := supportedLanguages[lang]; !ok {
			return "", 0, "", fmt.Errorf("%w: unsupported default_language %q", domain.ErrValidation, *language)
		}
		if !isLanguageAllowedForMarket(resolvedOpt, lang) {
			return "", 0, "", fmt.Errorf(
				"%w: default_language %q is not supported for %s (%d)",
				domain.ErrValidation,
				lang,
				resolvedOpt.Country,
				resolvedOpt.LocationCode,
			)
		}
		resolvedLang = lang
	} else if hasFallback && fallbackOpt.LocationCode == resolvedOpt.LocationCode && strings.TrimSpace(fallback.Language) != "" {
		resolvedLang = strings.TrimSpace(fallback.Language)
	} else {
		resolvedLang = resolvedOpt.DefaultLanguage
	}

	return resolvedOpt.Country, resolvedOpt.LocationCode, resolvedLang, nil
}

func normalizeCountryInput(raw string) (string, error) {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	if len(upper) != 2 {
		return "", fmt.Errorf("%w: default_country must be a 2-letter ISO code, got %q", domain.ErrValidation, raw)
	}
	if mapped, ok := isoCountryOverrides[upper]; ok {
		return mapped, nil
	}
	return upper, nil
}

func isLanguageAllowedForMarket(opt MarketOption, lang string) bool {
	if opt.GoogleAdsOnly {
		return true
	}
	if allowed, ok := multiLanguageLocations[opt.LocationCode]; ok {
		return slices.Contains(allowed, lang)
	}
	return lang == opt.DefaultLanguage
}
