package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

const (
	// mcpStdioMaxDBConns caps the stdio server's pool so it coexists with a running
	// quasarank web on the same database.
	mcpStdioMaxDBConns = 10
	// mcpShutdownTimeout bounds the job lease release after stdin EOF or SIGINT/SIGTERM.
	mcpShutdownTimeout = 5 * time.Second
	// mcpTokenRestartNote is written to stderr after every successful token mutation.
	mcpTokenRestartNote = "note: restart any running quasarank web process to pick up the updated .env token"

	mcpBearerTokenEnvKey = "QUASARANK_MCP_BEARER_TOKEN"
	mcpTokenRandomBytes  = 32
)

var (
	errMCPRequiresStdio = fmt.Errorf("%w: quasarank mcp requires --stdio; the HTTP transport is served by quasarank web at /mcp", domain.ErrValidation)
	errMCPTokenNoReveal = fmt.Errorf("%w: pass --reveal to print the new token once; it cannot be shown again", domain.ErrValidation)
	errMCPTokenNoStdin  = fmt.Errorf("%w: quasarank mcp token set requires --stdin so the token never appears in process arguments", domain.ErrValidation)
	errMCPTokenEmpty    = fmt.Errorf("%w: the token read from --stdin is empty; use quasarank mcp token clear to remove the stored token", domain.ErrValidation)
)

// nopWriteCloser adapts a writer to io.WriteCloser with a no-op Close, so the MCP transport
// never closes the process stdout.
type nopWriteCloser struct{ io.Writer }

// Close implements io.WriteCloser and does nothing.
func (nopWriteCloser) Close() error { return nil }

func newMCPCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var stdio bool
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve the Quasarank MCP server over stdio and manage the MCP bearer token",
		Long: "Serve the Model Context Protocol (MCP) server over stdin/stdout with --stdio.\n" +
			"stdout carries only JSON-RPC frames; every diagnostic goes to stderr.\n" +
			"The Streamable HTTP transport is served by quasarank web at /mcp.",
		Args: validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !stdio {
				return errMCPRequiresStdio
			}
			return runMCPStdio(cmd, deps, gf)
		},
	}
	cmd.Flags().BoolVar(&stdio, "stdio", false, "Serve MCP JSON-RPC over stdin/stdout until stdin closes or SIGINT/SIGTERM")
	cmd.AddCommand(newMCPTokenCmd(deps, gf))
	return cmd
}

// runMCPStdio bootstraps the DB-backed services and serves MCP over cmd's stdin/stdout. Nothing
// but the transport writes to cmd.OutOrStdout(), so a startup failure leaves stdout empty.
func runMCPStdio(cmd *cobra.Command, deps Deps, gf *globalFlags) error {
	sigCtx, stop := signal.NotifyContext(commandContext(cmd), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// One redacting, Warn-level stderr logger for the SDK (which logs session ids at Info), the
	// tool registry, the widget store and every DB-backed service, including site-audit jobs.
	logger := newCLIWarnLogger(cmd.ErrOrStderr())
	svcs, err := openDBServicesWithOptions(sigCtx, cmd, gf, dbServiceOptions{
		deps:        deps,
		maxConnsCap: mcpStdioMaxDBConns,
		logger:      logger,
	})
	if err != nil {
		return err
	}
	defer svcs.Close()

	baseURL := "http://127.0.0.1:" + strconv.Itoa(svcs.cfg.Server.Port)
	toolDeps := mcptransport.ToolDeps{
		ProjectToolDeps:    mcptransport.ProjectToolDeps{Projects: svcs.projects, Context: svcs.projCtx, Website: svcs.website},
		KeywordsToolDeps:   mcptransport.KeywordsToolDeps{Keywords: svcs.keywords},
		AuditToolDeps:      mcptransport.AuditToolDeps{Audits: svcs.audits},
		BacklinksToolDeps:  mcptransport.BacklinksToolDeps{Backlinks: svcs.backlinks},
		DomainSerpToolDeps: mcptransport.DomainSerpToolDeps{DomainIntel: svcs.domainIntel, Locations: svcs.locations},
		AIVisToolDeps: mcptransport.AIVisToolDeps{
			Config:   svcs.aivisConfig,
			Results:  svcs.aivisResults,
			Research: svcs.aivisResearch,
			Explorer: svcs.aivisExplorer,
		},
		RankToolDeps:     mcptransport.RankToolDeps{Rank: svcs.rank},
		GSCToolDeps:      mcptransport.GSCToolDeps{GSC: svcs.gsc},
		GA4ToolDeps:      mcptransport.GA4ToolDeps{GA4: svcs.ga4, Opportunities: svcs.opportunities},
		IndexNowToolDeps: mcptransport.IndexNowToolDeps{IndexNow: svcs.indexnow},
		ReportsToolDeps:  mcptransport.ReportsToolDeps{Reports: svcs.reporting.reports, Templates: svcs.reporting.templates},
		Widgets:          svcs.widgets,
		Logger:           logger,
		FallbackBaseURL:  baseURL,
	}
	deps.observeWiring(compositionWiring{root: "mcp", toolDeps: toolDeps, reporting: svcs.reporting})
	reg, err := mcptransport.NewDefaultRegistry(toolDeps)
	if err != nil {
		return fmt.Errorf("build mcp tool registry: %w", err)
	}
	server := mcptransport.NewServer(reg, mcptransport.ServerOptions{
		Version: deps.version(),
		Source:  mcptransport.SourceStdio,
		BaseURL: baseURL,
		Logger:  logger,
	})

	if err := svcs.jobsEngine.Start(sigCtx); err != nil {
		return fmt.Errorf("start local jobs engine: %w", err)
	}
	engineStopped := false
	shutdownEngine := func() error {
		if engineStopped {
			return nil
		}
		engineStopped = true
		shutdownCtx, cancel := context.WithTimeout(context.Background(), mcpShutdownTimeout)
		defer cancel()
		return svcs.jobsEngine.Shutdown(shutdownCtx)
	}
	defer func() { _ = shutdownEngine() }()

	runErr := server.Run(sigCtx, &mcp.IOTransport{
		Reader: io.NopCloser(cmd.InOrStdin()),
		Writer: nopWriteCloser{cmd.OutOrStdout()},
	})
	if err := shutdownEngine(); err != nil {
		logger.Warn("mcp stdio jobs engine shutdown incomplete", "err", err)
	}
	// SIGINT/SIGTERM is a requested, clean shutdown.
	if runErr != nil && sigCtx.Err() != nil && errors.Is(runErr, context.Canceled) {
		return nil
	}
	return runErr
}

func newMCPTokenCmd(_ Deps, gf *globalFlags) *cobra.Command {
	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Inspect or change the bearer token that protects quasarank web /mcp",
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Print whether an MCP bearer token is configured and where it comes from",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			envFile, explicit, err := resolveEnvFileTarget(cmd, gf)
			if err != nil {
				return err
			}
			format, fixed, err := resolveExplicitCLIFormat(cmd, gf)
			if err != nil {
				return err
			}
			st, dotEnv, dotEnvLoaded, err := inspectMCPTokenStatus(envFile, explicit)
			if err != nil {
				return err
			}
			if !fixed {
				if dotEnvLoaded {
					format = formatFromDotEnv(dotEnv)
				} else if explicit || !testing.Testing() {
					if vals, exists, loadErr := config.LoadDotEnvFile(envFile); loadErr == nil && exists {
						format = formatFromDotEnv(vals)
					} else {
						format = config.DefaultFormat
					}
				} else {
					format = config.DefaultFormat
				}
			}
			return writeMCPTokenStatus(cmd.OutOrStdout(), format, st)
		},
	}

	var reveal bool
	generateCmd := &cobra.Command{
		Use:   "generate",
		Short: "Mint and store a random 256-bit token in .env, printing it once (requires --reveal)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !reveal {
				return errMCPTokenNoReveal
			}
			if err := checkMCPTokenProcessEnvLock(); err != nil {
				return err
			}
			if cmd.Flags().Changed("format") {
				if _, err := normalizeFormat(gf.format); err != nil {
					return err
				}
			}
			envFile, _, err := resolveEnvFileTarget(cmd, gf)
			if err != nil {
				return err
			}

			buf := make([]byte, mcpTokenRandomBytes)
			if _, err := rand.Read(buf); err != nil {
				return fmt.Errorf("generate mcp token: %w", err)
			}
			token := hex.EncodeToString(buf)
			if err := config.UpsertDotEnvKey(envFile, mcpBearerTokenEnvKey, &token); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), token); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.ErrOrStderr(), mcpTokenRestartNote)
			return err
		},
	}
	generateCmd.Flags().BoolVar(&reveal, "reveal", false, "Print the new token once on stdout (required)")

	var useStdin bool
	setCmd := &cobra.Command{
		Use:   "set",
		Short: "Store a token read from stdin in .env (32-512 characters from [A-Za-z0-9._~+/=-])",
		Long: "Store a bearer token read from stdin in .env, so it never appears in process arguments.\n" +
			"stdin holds at most 8192 bytes; one trailing newline is trimmed.",
		Args: validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !useStdin {
				return errMCPTokenNoStdin
			}
			if err := checkMCPTokenProcessEnvLock(); err != nil {
				return err
			}
			target, err := resolveMCPTokenTarget(cmd, gf)
			if err != nil {
				return err
			}

			raw, err := readBoundedSecret(cmd.InOrStdin(), "--stdin")
			if err != nil {
				return err
			}
			token := strings.TrimSpace(raw)
			if token == "" {
				return errMCPTokenEmpty
			}
			if err := config.ValidateMCPBearerToken(token); err != nil {
				return fmt.Errorf("%w: %w", domain.ErrValidation, err)
			}
			if err := config.UpsertDotEnvKey(target.envFile, mcpBearerTokenEnvKey, &token); err != nil {
				return err
			}
			return writeMCPTokenMutationResult(cmd, target.format, mcpTokenStatus{Configured: true, Source: "dotenv"})
		},
	}
	setCmd.Flags().BoolVar(&useStdin, "stdin", false, "Read the token from standard input (required)")

	clearCmd := &cobra.Command{
		Use:   "clear",
		Short: "Remove the stored MCP bearer token from .env",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkMCPTokenProcessEnvLock(); err != nil {
				return err
			}
			target, err := resolveMCPTokenTarget(cmd, gf)
			if err != nil {
				return err
			}
			if err := config.UpsertDotEnvKey(target.envFile, mcpBearerTokenEnvKey, nil); err != nil {
				return err
			}
			return writeMCPTokenMutationResult(cmd, target.format, mcpTokenStatus{Configured: false, Source: "default"})
		},
	}

	tokenCmd.AddCommand(statusCmd, generateCmd, setCmd, clearCmd)
	return tokenCmd
}

type mcpTokenStatus struct {
	Configured bool   `json:"configured"`
	Source     string `json:"source"`
}

type mcpTokenTarget struct {
	envFile  string
	explicit bool
	format   string
}

// resolveMCPTokenTarget resolves the target .env path and output format for DB-free
// `quasarank mcp token` commands without invoking full config.Load validation, so unrelated
// invalid keys or a malformed existing token in .env never wedge token management.
func resolveMCPTokenTarget(cmd *cobra.Command, gf *globalFlags) (mcpTokenTarget, error) {
	envFile, explicit, err := resolveEnvFileTarget(cmd, gf)
	if err != nil {
		return mcpTokenTarget{}, err
	}
	format, fixed, err := resolveExplicitCLIFormat(cmd, gf)
	if err != nil {
		return mcpTokenTarget{}, err
	}
	if !fixed {
		format = config.DefaultFormat
		if explicit || !testing.Testing() {
			if dotEnv, exists, loadErr := config.LoadDotEnvFile(envFile); loadErr == nil && exists {
				format = formatFromDotEnv(dotEnv)
			}
		}
	}
	return mcpTokenTarget{
		envFile:  envFile,
		explicit: explicit,
		format:   format,
	}, nil
}

// mcpTokenEnvLockError names QUASARANK_MCP_BEARER_TOKEN when it is exported in the process
// environment and overrides stored tokens. It wraps domain.ErrValidation.
func mcpTokenEnvLockError() error {
	return fmt.Errorf("%w: %s is set in the environment and overrides stored tokens; unset it first", domain.ErrValidation, mcpBearerTokenEnvKey)
}

// checkMCPTokenProcessEnvLock refuses mutations when QUASARANK_MCP_BEARER_TOKEN is exported
// in the process environment.
func checkMCPTokenProcessEnvLock() error {
	if val, set := config.LookupProcessEnv(mcpBearerTokenEnvKey); set && val != "" {
		return mcpTokenEnvLockError()
	}
	return nil
}

// inspectMCPTokenStatus determines whether an MCP bearer token is configured and whether it
// comes from Process ENV ("env"), the target .env file ("dotenv"), or is unset ("default").
// It reads envFile at most once and skips disk reads during go test unless explicit is true.
func inspectMCPTokenStatus(envFile string, explicit bool) (mcpTokenStatus, map[string]string, bool, error) {
	if val, set := config.LookupProcessEnv(mcpBearerTokenEnvKey); set && val != "" {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return mcpTokenStatus{}, nil, false, fmt.Errorf("%w: invalid %s: %w", domain.ErrValidation, mcpBearerTokenEnvKey, config.ErrInvalidMCPBearerToken)
		}
		if err := config.ValidateMCPBearerToken(trimmed); err != nil {
			return mcpTokenStatus{}, nil, false, fmt.Errorf("%w: invalid %s: %w", domain.ErrValidation, mcpBearerTokenEnvKey, err)
		}
		return mcpTokenStatus{Configured: true, Source: "env"}, nil, false, nil
	}
	if !explicit && testing.Testing() {
		return mcpTokenStatus{Configured: false, Source: "default"}, nil, false, nil
	}
	dotEnv, exists, err := config.LoadDotEnvFile(envFile)
	if err != nil {
		return mcpTokenStatus{}, nil, true, err
	}
	if exists {
		if val, set := config.LookupDotEnv(dotEnv, mcpBearerTokenEnvKey); set && val != "" {
			trimmed := strings.TrimSpace(val)
			if trimmed == "" {
				return mcpTokenStatus{}, dotEnv, true, fmt.Errorf("%w: invalid %s: %w", domain.ErrValidation, mcpBearerTokenEnvKey, config.ErrInvalidMCPBearerToken)
			}
			if err := config.ValidateMCPBearerToken(trimmed); err != nil {
				return mcpTokenStatus{}, dotEnv, true, fmt.Errorf("%w: invalid %s: %w", domain.ErrValidation, mcpBearerTokenEnvKey, err)
			}
			return mcpTokenStatus{Configured: true, Source: "dotenv"}, dotEnv, true, nil
		}
	}
	return mcpTokenStatus{Configured: false, Source: "default"}, dotEnv, true, nil
}

// writeMCPTokenStatus prints configured/source only; the token value is never rendered.
func writeMCPTokenStatus(w io.Writer, format string, st mcpTokenStatus) error {
	if format == config.FormatJSON {
		return json.NewEncoder(w).Encode(st)
	}
	_, err := fmt.Fprintf(w, "configured: %t\nsource: %s\n", st.Configured, st.Source)
	return err
}

func writeMCPTokenMutationResult(cmd *cobra.Command, format string, st mcpTokenStatus) error {
	if err := writeMCPTokenStatus(cmd.OutOrStdout(), format, st); err != nil {
		return err
	}
	_, err := fmt.Fprintln(cmd.ErrOrStderr(), mcpTokenRestartNote)
	return err
}
