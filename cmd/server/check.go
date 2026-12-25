package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"

	"github.com/rocry/smolllm-server/internal/check"
	"github.com/rocry/smolllm-server/internal/config"
)

// runCheck is `smolllm-server check`: every alias leg against its provider's
// model list. An error, so a nonzero exit, when a leg has a problem.
func runCheck(configPath string, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("check", flag.ExitOnError)
	flagConfig := flags.String("config", configPath, "path to config.yaml (default: as for serving)")
	flagJSON := flags.Bool("json", false, "print the report as JSON")
	_ = flags.Parse(args) // ExitOnError
	if flags.NArg() > 0 {
		return fmt.Errorf("check takes no argument %q", flags.Arg(0))
	}

	path, err := config.ResolvePath(*flagConfig)
	if err != nil {
		return fmt.Errorf("resolve config path: %w", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	// The env file wins over the shell's exports: the service has only the file.
	if err := cfg.ReloadEnvFile(); err != nil {
		return err
	}
	report, err := check.Run(context.Background(), cfg, http.DefaultClient)
	if err != nil {
		return err
	}
	if *flagJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(report)
	} else {
		err = report.Text(out)
	}
	if err != nil {
		return err
	}
	if n := report.Count(check.Problem); n > 0 {
		return fmt.Errorf("%d alias legs have a problem", n)
	}
	return nil
}
