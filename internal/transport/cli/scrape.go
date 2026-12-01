package cli

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
)

const (
	scrapeModeOnboarding = "onboarding"
	scrapeModeMapLinks   = "map-links"
	scrapeModeReadPages  = "read-pages"

	scrapeExcerptMaxRunes = 160
)

func newScrapeCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		mode       string
		maxPages   int
		maxURLs    int
		jsFallback bool
	)

	cmd := &cobra.Command{
		Use:   "scrape <url> [additional-urls...]",
		Short: "Run SSRF-hardened lightweight site scraper without database writes",
		Args:  validationArgs(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("format") {
				if _, err := normalizeFormat(gf.format); err != nil {
					return err
				}
			}

			normMode := strings.ToLower(strings.TrimSpace(mode))
			switch normMode {
			case scrapeModeOnboarding, scrapeModeMapLinks:
				if len(args) != 1 {
					return fmt.Errorf("%w: mode %q accepts exactly 1 URL, received %d", domain.ErrValidation, normMode, len(args))
				}
			case scrapeModeReadPages:
			default:
				return fmt.Errorf("%w: invalid --mode %q: must be onboarding, map-links, or read-pages", domain.ErrValidation, mode)
			}

			if cmd.Flags().Changed("max-pages") && maxPages < 1 {
				return fmt.Errorf("%w: --max-pages must be >= 1", domain.ErrValidation)
			}
			if cmd.Flags().Changed("max-urls") && maxURLs < 1 {
				return fmt.Errorf("%w: --max-urls must be >= 1", domain.ErrValidation)
			}

			cfg, err := config.Load(buildFlagOverrides(cmd, gf))
			if err != nil {
				return err
			}

			ng, _ := buildOutboundNetGuard(cfg, deps.ScraperNetGuard,
				netguard.WithTimeout(scrape.FetchTimeout),
				netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
			)

			var rendererProvider func() domain.PageRenderer
			if jsFallback {
				reg, regErr := newProviderRegistry(cfg, deps.ScraperNetGuard, provider.LocalImplementations{})
				if regErr != nil {
					return regErr
				}
				rendererProvider = func() domain.PageRenderer {
					return reg.PageRenderer()
				}
			}

			scraper := scrape.New(ng, rendererProvider)
			ctx := commandContext(cmd)
			out := cmd.OutOrStdout()

			switch normMode {
			case scrapeModeOnboarding:
				effectiveMax := scrape.DefaultOnboardingMaxPages
				if cmd.Flags().Changed("max-pages") {
					effectiveMax = maxPages
				}
				res, err := scraper.ScrapeOnboarding(ctx, args[0], scrape.OnboardingOptions{
					MaxPages:              effectiveMax,
					AllowJSRenderFallback: jsFallback,
				})
				if err != nil {
					return err
				}
				if res.Pages == nil {
					res.Pages = []scrape.ScrapedPage{}
				}
				if cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeSiteReadText(out, res)

			case scrapeModeMapLinks:
				res, err := scraper.MapLinks(ctx, args[0], maxURLs)
				if err != nil {
					return err
				}
				if res.URLs == nil {
					res.URLs = []string{}
				}
				if cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeMapLinksText(out, res)

			case scrapeModeReadPages:
				effectiveMax := scrape.DefaultReadPagesMax
				if cmd.Flags().Changed("max-pages") {
					effectiveMax = maxPages
				}
				res, err := scraper.ReadPages(ctx, args, scrape.ReadPagesOptions{
					MaxPages:              effectiveMax,
					AllowJSRenderFallback: jsFallback,
				})
				if err != nil {
					return err
				}
				if res.Pages == nil {
					res.Pages = []scrape.ScrapedPage{}
				}
				if cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeSiteReadText(out, res)

			default:
				return fmt.Errorf("%w: unsupported scrape mode %q", domain.ErrValidation, mode)
			}
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&mode, "mode", scrapeModeOnboarding, "Scrape mode: onboarding, map-links, or read-pages")
	flags.IntVar(&maxPages, "max-pages", scrape.DefaultOnboardingMaxPages, "Maximum number of pages to read")
	flags.IntVar(&maxURLs, "max-urls", scrape.DefaultMapLinksMax, "Maximum number of URLs to discover in map-links mode")
	flags.BoolVar(&jsFallback, "js-fallback", false, "Allow optional data.js_renderer fallback when blocked")

	return cmd
}

func writeSiteReadText(w io.Writer, res scrape.SiteReadResult) error {
	if res.RootURL != "" {
		if _, err := fmt.Fprintf(w, "root_url: %s (pages=%d blocked=%t)\n", res.RootURL, len(res.Pages), res.Blocked); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "pages=%d blocked=%t\n", len(res.Pages), res.Blocked); err != nil {
			return err
		}
	}

	for i, p := range res.Pages {
		title := "(no title)"
		if p.Title != nil && strings.TrimSpace(*p.Title) != "" {
			title = *p.Title
		}
		chars := utf8.RuneCountInString(p.Text)
		jsTag := ""
		if p.RenderedViaJS {
			jsTag = " [js]"
		}
		if _, err := fmt.Fprintf(w, "%d. %s | %s (%d chars)%s\n", i+1, p.URL, title, chars, jsTag); err != nil {
			return err
		}
		if excerpt := truncateExcerpt(p.Text, scrapeExcerptMaxRunes); excerpt != "" {
			if _, err := fmt.Fprintf(w, "   %s\n", excerpt); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeMapLinksText(w io.Writer, res scrape.MapLinksResult) error {
	if _, err := fmt.Fprintf(w, "root_url: %s (urls=%d blocked=%t)\n", res.RootURL, len(res.URLs), res.Blocked); err != nil {
		return err
	}
	for _, u := range res.URLs {
		if _, err := fmt.Fprintln(w, u); err != nil {
			return err
		}
	}
	return nil
}

func truncateExcerpt(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:maxRunes]) + "..."
}
