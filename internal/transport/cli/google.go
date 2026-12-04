package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

// googleAuthExitCode is the exit code of a consent that failed or timed out
// (an upstream outcome, like the other first-party failures).
const googleAuthExitCode = 3

const projectFlagUsage = "Project UUID, domain, name, or slug (optional when exactly one active project exists)"

func newGoogleCmd(deps Deps, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "google",
		Short: "Connect, inspect, and disconnect the local Google OAuth grant for Search Console and GA4",
	}
	cmd.AddCommand(
		newGoogleAuthCmd(deps, gf),
		newGoogleStatusCmd(deps, gf),
		newGoogleDisconnectCmd(deps, gf),
	)
	return cmd
}

// googleAuthConfigMissing wraps domain.ErrAuthConfigMissing (exit 2) with a setup hint.
func googleAuthConfigMissing() error {
	return fmt.Errorf("%w (AUTH_CONFIG_MISSING): set QUASARANK_GOOGLE_OAUTH_CLIENT_ID (plus QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET for a web client) in the environment or .env, then run `quasarank google auth` again",
		domain.ErrAuthConfigMissing)
}

func newGoogleAuthCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		serviceFlag  string
		callbackPort int
		noOpen       bool
		timeout      time.Duration
	)
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Connect Google with PKCE through a temporary loopback callback listener",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			provider := strings.TrimSpace(serviceFlag)
			if _, _, err := google.ScopesFor(provider); err != nil {
				return err
			}
			if timeout <= 0 {
				return fmt.Errorf("%w: --timeout must be positive", domain.ErrValidation)
			}
			portChanged := cmd.Flags().Changed("callback-port")
			if portChanged && (callbackPort < 0 || callbackPort > 65535) {
				return fmt.Errorf("%w: invalid --callback-port %d: must be between 0 and 65535", domain.ErrValidation, callbackPort)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()
			if !svcs.google.OAuthConfigured() {
				return googleAuthConfigMissing()
			}
			projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectFlag)
			if err != nil {
				return err
			}
			port := svcs.cfg.Server.OAuthCallbackPort
			if portChanged {
				port = callbackPort
			}

			waitCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			listener, err := httpserver.StartGoogleCallbackListener(waitCtx, svcs.google, port, timeout)
			if err != nil {
				return fmt.Errorf("%w: cannot listen for the OAuth callback on 127.0.0.1:%d (%v); pass --callback-port <port> to choose a free port", domain.ErrConflict, port, err)
			}
			defer func() { _ = listener.Close() }()

			start, err := svcs.google.StartAuth(waitCtx, google.StartAuthRequest{
				ProjectID:     projectID,
				Provider:      provider,
				RedirectURI:   listener.RedirectURI(),
				WaitForResult: true,
			})
			if err != nil {
				if errors.Is(err, domain.ErrAuthConfigMissing) {
					return googleAuthConfigMissing()
				}
				return err
			}

			jsonOut := svcs.cfg.Format == config.FormatJSON
			prompt := cmd.OutOrStdout()
			if jsonOut {
				prompt = cmd.ErrOrStderr()
			}
			if _, err := fmt.Fprintf(prompt, "Open this URL in your browser to connect Google (%s):\n%s\nWaiting up to %s for the Google callback on %s ...\n",
				provider, start.AuthorizationURL, timeout, start.RedirectURI); err != nil {
				return err
			}
			if !noOpen {
				openBrowser := deps.OpenBrowser
				if openBrowser == nil {
					openBrowser = defaultOpenBrowser
				}
				if openErr := openBrowser(start.AuthorizationURL); openErr != nil {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning: failed to open the browser; open the URL above manually")
				}
			}

			outcome, ok := waitGoogleOutcome(waitCtx, start.Result)
			if !ok {
				return cliExitError{code: googleAuthExitCode, err: fmt.Errorf("timed out after %s waiting for the Google callback; run `quasarank google auth` again", timeout)}
			}
			if outcome.Status != google.CallbackStatusConnected {
				return cliExitError{code: googleAuthExitCode, err: fmt.Errorf("google authorization failed: %s", outcome.ErrorCode)}
			}
			return writeGoogleAuthOutcome(cmd.OutOrStdout(), jsonOut, projectID, provider)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&serviceFlag, "service", "", "Google service to connect: gsc, ga4, or both (required)")
	flags.IntVar(&callbackPort, "callback-port", config.DefaultOAuthCallbackPort, "Loopback port of the temporary OAuth callback listener (0 for an ephemeral port)")
	flags.BoolVar(&noOpen, "no-open", false, "Print the consent URL without opening the system browser")
	flags.DurationVar(&timeout, "timeout", httpserver.DefaultGoogleCallbackTimeout, "How long to wait for the Google callback")
	_ = cmd.MarkFlagRequired("service")
	return cmd
}

// waitGoogleOutcome waits for the callback outcome. It reports false when ctx
// ends first and no outcome was delivered.
func waitGoogleOutcome(ctx context.Context, result <-chan google.CallbackOutcome) (google.CallbackOutcome, bool) {
	select {
	case outcome := <-result:
		return outcome, true
	case <-ctx.Done():
		select {
		case outcome := <-result:
			return outcome, true
		default:
			return google.CallbackOutcome{}, false
		}
	}
}

func writeGoogleAuthOutcome(w io.Writer, jsonOut bool, projectID uuid.UUID, provider string) error {
	if jsonOut {
		return writeIndentedJSON(w, map[string]any{
			"project_id": projectID,
			"provider":   provider,
			"status":     google.CallbackStatusConnected,
		})
	}
	_, err := fmt.Fprintf(w, "Google %s connected for project %s.\n", provider, projectID)
	return err
}

func newGoogleStatusCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectFlag string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the OAuth client state and the Search Console and GA4 connections",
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
			st, err := svcs.google.Status(ctx, projectID)
			if err != nil {
				return err
			}
			secretSet := strings.TrimSpace(svcs.cfg.External.GoogleOAuth.ClientSecret) != ""
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, struct {
					ProjectID uuid.UUID `json:"project_id"`
					google.Status
					OAuthClientSecretSet bool `json:"oauth_client_secret_set"`
				}{projectID, st, secretSet})
			}
			return writeGoogleStatusText(out, projectID, st, secretSet)
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", projectFlagUsage)
	return cmd
}

func writeGoogleStatusText(w io.Writer, projectID uuid.UUID, st google.Status, secretSet bool) error {
	lines := [][2]string{
		{"project_id", projectID.String()},
		{"oauth_configured", fmt.Sprint(st.OAuthConfigured)},
		{"oauth_client_secret_set", fmt.Sprint(secretSet)},
		{"gsc.connected", fmt.Sprint(st.GSC.Connected)},
		{"gsc.auth_status", strOrDash(st.GSC.AuthStatus)},
		{"gsc.site_url", strOrDash(st.GSC.SiteURL)},
		{"gsc.account_email", strOrDash(st.GSC.AccountEmail)},
		{"gsc.last_error_code", strOrDash(st.GSC.LastErrorCode)},
		{"ga4.connected", fmt.Sprint(st.GA4.Connected)},
		{"ga4.auth_status", strOrDash(st.GA4.AuthStatus)},
		{"ga4.property_id", strOrDash(st.GA4.PropertyID)},
		{"ga4.property_display_name", strOrDash(st.GA4.PropertyDisplayName)},
		{"ga4.account_email", strOrDash(st.GA4.AccountEmail)},
		{"ga4.last_error_code", strOrDash(st.GA4.LastErrorCode)},
	}
	for _, l := range lines {
		if _, err := fmt.Fprintf(w, "%s: %s\n", l[0], l[1]); err != nil {
			return err
		}
	}
	return nil
}

func newGoogleDisconnectCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectFlag, serviceFlag string
	cmd := &cobra.Command{
		Use:   "disconnect",
		Short: "Remove a Search Console or GA4 connection and revoke the grant when it was the last one",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			provider := strings.TrimSpace(serviceFlag)
			if provider != google.ProviderGSC && provider != google.ProviderGA4 {
				return fmt.Errorf("%w: --service must be gsc or ga4", domain.ErrValidation)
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
			res, err := svcs.google.Disconnect(ctx, provider, projectID)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, struct {
					ProjectID uuid.UUID `json:"project_id"`
					Provider  string    `json:"provider"`
					google.DisconnectResult
				}{projectID, provider, res})
			}
			_, err = fmt.Fprintf(out, "provider: %s\ndisconnected: %v\ntoken_revoked: %v\n", provider, res.Disconnected, res.TokenRevoked)
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", projectFlagUsage)
	flags.StringVar(&serviceFlag, "service", "", "Connection to remove: gsc or ga4 (required)")
	_ = cmd.MarkFlagRequired("service")
	return cmd
}

// strOrDash renders an optional string, "-" when nil or blank.
func strOrDash(p *string) string {
	if p == nil || strings.TrimSpace(*p) == "" {
		return "-"
	}
	return *p
}
