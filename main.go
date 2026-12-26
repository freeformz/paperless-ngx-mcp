package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
)

var version = "dev"

// stdioWorkers is how many tool calls the stdio server runs at once. Task
// waits and AI calls (up to PAPERLESS_MCP_AI_TIMEOUT) each hold one.
const stdioWorkers = 20

func main() {
	if err := rootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}

func rootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "paperless-ngx-mcp",
		Short: "MCP server for Paperless-ngx document management",
		Long:  "paperless-ngx-mcp is an MCP server that exposes the Paperless-ngx REST API as MCP tools for AI agents.",
	}
	cmd.Version = version
	cmd.AddCommand(mcpCmd())
	return cmd
}

func mcpCmd() *cobra.Command {
	var downloadConcurrency int

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Start MCP server (stdio)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if downloadConcurrency < 1 {
				return fmt.Errorf(`invalid argument "%d" for "--download-concurrency" flag: must be at least 1`, downloadConcurrency)
			}
			// Flags are parsed and checked by now. Usage helps with a flag error,
			// not with the errors from here on, whose messages say what went wrong.
			cmd.SilenceUsage = true

			baseURL := os.Getenv("PAPERLESS_URL")
			if baseURL == "" {
				return fmt.Errorf("PAPERLESS_URL environment variable is required")
			}

			token := os.Getenv("PAPERLESS_TOKEN")
			if token == "" {
				return fmt.Errorf("PAPERLESS_TOKEN environment variable is required")
			}

			// Install signal handling before the temp download dir exists, so the
			// deferred removal below runs on every exit path the process can catch.
			// Go's default action for SIGINT, SIGTERM and SIGHUP exits without
			// running defers. So does SIGPIPE, raised when a response is written to
			// stdout after the host has gone; ignored, that write fails with EPIPE
			// instead. SIGHUP and SIGPIPE are never raised on Windows.
			signal.Ignore(syscall.SIGPIPE)
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			// Until stop runs, NotifyContext swallows every signal after the
			// first. Restoring the default action once shutdown starts lets a
			// second signal end a stalled shutdown immediately, at the cost of
			// skipping the cleanup below.
			context.AfterFunc(ctx, stop)

			dl, err := NewDownloader(downloadConcurrency, downloadDirFromEnv(os.Getenv("PAPERLESS_MCP_DOWNLOAD_DIR")))
			if err != nil {
				return fmt.Errorf("create downloader: %w", err)
			}
			defer removeDownloadDir(dl.Dir(), cmd.ErrOrStderr())

			aiTimeout, err := aiTimeoutFromEnv(os.Getenv("PAPERLESS_MCP_AI_TIMEOUT"))
			if err != nil {
				return err
			}
			client := NewClient(baseURL, token)
			client.SetAITimeout(aiTimeout)
			srv := NewServer(client, dl)
			// Tool calls that wait for a task hold a worker for up to the wait
			// timeout; mcp-go's default of 5 workers would let a few waits stall
			// every other call. Past 20 running and 100 queued calls, mcp-go runs
			// a call on its read loop, which would block reading stdin.
			stdio := server.NewStdioServer(srv)
			server.WithWorkerPoolSize(stdioWorkers)(stdio)
			err = stdio.Listen(ctx, os.Stdin, os.Stdout)
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				// Listen returns ctx's error once a signal cancels it. Shutting
				// down on request is a success, and there is nothing to report.
				return nil
			}
			return err
		},
	}

	cmd.Flags().IntVar(&downloadConcurrency, "download-concurrency", 5, "Max parallel document downloads")
	return cmd
}

// removeDownloadDir deletes the temp download dir at shutdown. A failure
// leaves downloaded documents on disk, so it is reported to stderr (stdout is
// the JSON-RPC stream); it doesn't change the exit status.
func removeDownloadDir(dir string, stderr io.Writer) {
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintf(stderr, "couldn't delete the temp download directory %s, delete it by hand: %s\n", dir, err)
	}
}

// maxAITimeoutSeconds bounds PAPERLESS_MCP_AI_TIMEOUT.
const maxAITimeoutSeconds = 3600

// aiTimeoutFromEnv reads PAPERLESS_MCP_AI_TIMEOUT: whole seconds from 1 to
// 3600. Unset, or an MCPB template left unsubstituted because the optional
// setting is empty, means the default. A whole-number float ("300.0", as an
// MCPB number field may give) is accepted.
func aiTimeoutFromEnv(value string) (time.Duration, error) {
	v := strings.TrimSpace(value)
	if v == "" || strings.Contains(v, "${") {
		return defaultAITimeout, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f != math.Trunc(f) || f < 1 || f > maxAITimeoutSeconds {
		return 0, fmt.Errorf("PAPERLESS_MCP_AI_TIMEOUT must be whole seconds from 1 to %d, got %q", maxAITimeoutSeconds, value)
	}
	return time.Duration(f) * time.Second, nil
}
