package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/urfave/cli/v3"

	"pkdindustries/soulshack/internal/bot"
	"pkdindustries/soulshack/internal/config"
)

func main() {
	// Create a context that cancels on SIGINT or SIGTERM
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, os.Args, os.Environ(), bot.Run, os.Stdout, os.Stderr, isTerminal(os.Stderr)); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(
	ctx context.Context,
	args []string,
	environ []string,
	runner func(context.Context, *config.Configuration) error,
	out io.Writer,
	errOut io.Writer,
	stderrTTY bool,
) error {
	cmd := &cli.Command{
		Name:      "soulshack",
		Usage:     "because real people are overrated",
		Version:   bot.Version + " - http://github.com/pkdindustries/soulshack",
		Flags:     config.GetFlags(),
		Writer:    out,
		ErrWriter: errOut,
		Action: func(_ context.Context, c *cli.Command) error {
			if len(args) <= 1 && !hasSoulshackEnv(environ) {
				return cli.ShowAppHelp(c)
			}
			cfg, err := config.NewConfiguration(c)
			if err != nil {
				return err
			}
			if stderrTTY && cfg.Bot.LogFormat != "json" {
				fmt.Fprintf(errOut, "%s\n", bot.GetBanner())
			}
			// Use our cancellable context, not the CLI's context
			return runner(ctx, cfg)
		},
	}

	return cmd.Run(ctx, args)
}

func hasSoulshackEnv(environ []string) bool {
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "SOULSHACK_") && v != "" {
			return true
		}
	}
	return false
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}
