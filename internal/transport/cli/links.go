package cli

import (
	"io"

	"github.com/spf13/cobra"
)

const (
	docsURL        = "https://quasarank.com/docs"
	freeReportURL  = "https://quasarank.com/free-visibility-report?utm_source=oss&utm_medium=cli"
	docsHelpLine   = "Docs & deployment guide: " + docsURL
	freeReportLine = "Live AI search visibility report (ChatGPT / Gemini / Google AI Overviews, free, no signup): " + freeReportURL
)

// writeAuditFooter writes the two-line completion footer after a blank line.
func writeAuditFooter(w io.Writer) error {
	_, err := io.WriteString(w, "\n"+docsHelpLine+"\n"+freeReportLine+"\n")
	return err
}

// installDocsHelpFooter makes every help page end with the canonical docs line.
// Cobra resolves HelpFunc through parents, so subcommands inherit it.
func installDocsHelpFooter(root *cobra.Command) {
	base := root.HelpFunc()
	root.SetHelpFunc(func(c *cobra.Command, args []string) {
		base(c, args)
		_, _ = io.WriteString(c.OutOrStdout(), "\n"+docsHelpLine+"\n")
	})
}
