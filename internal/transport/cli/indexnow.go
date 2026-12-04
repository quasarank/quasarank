package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

// maxSubmitInputLine caps one line of a URL file or stdin; real URLs are far
// shorter (indexnow.MaxURLLength) and the service rejects longer ones anyway.
const maxSubmitInputLine = 64 << 10

func newIndexNowCmd(deps Deps, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "indexnow",
		Short: "Manage the project IndexNow key, verify key files, and submit URLs",
	}
	cmd.AddCommand(
		newIndexNowKeyCmd(deps, gf),
		newIndexNowVerifyCmd(deps, gf),
		newIndexNowSubmitCmd(deps, gf),
	)
	return cmd
}

func newIndexNowKeyCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		ensure      bool
	)
	cmd := &cobra.Command{
		Use:   "key",
		Short: "Show the project IndexNow key; --ensure creates a 32-hex key when absent",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			var info indexnow.KeyInfo
			if ensure {
				info, err = svcs.indexnow.EnsureKey(ctx, projectID)
			} else {
				info, err = svcs.indexnow.GetKey(ctx, projectID)
			}
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, info)
			}
			key := "none"
			if info.Key != nil {
				key = *info.Key
			}
			if _, err := fmt.Fprintf(out, "domain: %s\nkey: %s\n", firstPartyCell(info.Domain), key); err != nil {
				return err
			}
			switch {
			case info.Created:
				_, err = fmt.Fprintln(out, "created: true (serve the key at https://<host>/<key>.txt, then run `quasarank indexnow verify`)")
			case info.Key == nil:
				_, err = fmt.Fprintln(out, "Run `quasarank indexnow key --ensure` to create one.")
			}
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.BoolVar(&ensure, "ensure", false, "Create the key atomically when the project has none")
	return cmd
}

func newIndexNowVerifyCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectFlag string
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check the root key file on the bare and www hosts (seven states)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			res, err := svcs.indexnow.VerifyProject(ctx, projectID)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "HOST\tSTATUS\tKEY_FILE_URL\tREMEDIATION")
			for _, h := range res.Hosts {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", firstPartyCell(h.Host), h.Status, firstPartyCell(h.URL), firstPartyCell(h.Remediation))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", projectFlagUsage)
	return cmd
}

func newIndexNowSubmitCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag string
		fileFlag    string
	)
	cmd := &cobra.Command{
		Use:   "submit [url...]",
		Short: "Submit URLs (arguments, --file, or - for stdin) through the Bing, Yandex, Yep cascade",
		Args:  validationArgs(cobra.ArbitraryArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			urls, err := collectSubmitURLs(cmd.InOrStdin(), fileFlag, args)
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			res, err := svcs.indexnow.Submit(ctx, projectID, urls)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			return writeIndexNowSubmitText(out, res)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&fileFlag, "file", "", "Read URLs from this file, one per line")
	return cmd
}

// collectSubmitURLs gathers positional URLs, the --file lines and, for a "-"
// argument, the stdin lines, in that order. Blank lines are skipped. No URL at
// all is a validation error.
func collectSubmitURLs(stdin io.Reader, file string, args []string) ([]string, error) {
	var urls []string
	readStdin := false
	for _, a := range args {
		if a == "-" {
			readStdin = true
			continue
		}
		if a = strings.TrimSpace(a); a != "" {
			urls = append(urls, a)
		}
	}
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return nil, fmt.Errorf("%w: open --file: %v", domain.ErrValidation, err)
		}
		lines, err := readURLLines(f)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		urls = append(urls, lines...)
	}
	if readStdin {
		lines, err := readURLLines(stdin)
		if err != nil {
			return nil, err
		}
		urls = append(urls, lines...)
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("%w: no URLs given: pass URLs as arguments, --file <path>, or - to read stdin", domain.ErrValidation)
	}
	if len(urls) > indexnow.MaxSubmitURLs {
		return nil, fmt.Errorf("%w: at most %d URLs per submission, got %d", domain.ErrValidation, indexnow.MaxSubmitURLs, len(urls))
	}
	return urls, nil
}

func readURLLines(r io.Reader) ([]string, error) {
	var out []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), maxSubmitInputLine)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			out = append(out, line)
		}
		if len(out) > indexnow.MaxSubmitURLs {
			return nil, fmt.Errorf("%w: at most %d URLs per submission", domain.ErrValidation, indexnow.MaxSubmitURLs)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%w: read URLs: %v", domain.ErrValidation, err)
	}
	return out, nil
}

func writeIndexNowSubmitText(w io.Writer, res indexnow.SubmitResult) error {
	if res.KeyCreated {
		if _, err := fmt.Fprintln(w, "IndexNow key created for this project (see `quasarank indexnow key`)."); err != nil {
			return err
		}
	}
	tw := newTabWriter(w)
	_, _ = fmt.Fprintln(tw, "HOST\tURLS\tKEY_FILE\tSTATUS\tENGINE\tHTTP\tMESSAGE")
	for _, h := range res.Hosts {
		engine, status := "-", "-"
		if h.Engine != nil {
			engine = firstPartyCell(*h.Engine)
		}
		if h.HTTPStatus != nil {
			status = strconv.Itoa(*h.HTTPStatus)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n", firstPartyCell(h.Host), h.URLCount, h.KeyFileStatus, h.Status, engine, status, firstPartyCell(h.Message))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(res.Skipped) == 0 {
		return nil
	}
	if _, err := fmt.Fprintf(w, "skipped (%d):\n", len(res.Skipped)); err != nil {
		return err
	}
	tw = newTabWriter(w)
	for _, s := range res.Skipped {
		_, _ = fmt.Fprintf(tw, "  %s\t%s\n", firstPartyCell(s.URL), s.Reason)
	}
	return tw.Flush()
}
