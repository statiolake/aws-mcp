package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/statiolake/aws-mcp/internal/mcpx"
	"github.com/statiolake/aws-mcp/internal/script"
)

// Config is the server configuration, from flags with AWS_MCP_* environment
// variables as defaults.
type Config struct {
	AWSCLI      string
	Region      string
	Profile     string
	CallTimeout time.Duration
	// AuthRefresh signs in again when credentials expire (argv); see
	// caller.CLI.AuthRefresh.
	AuthRefresh        []string
	AuthRefreshTimeout time.Duration
	Limits             script.Limits
	MaxBody            int64
}

func parseConfig(args []string, getenv func(string) string, stderr io.Writer) (*Config, bool, error) {
	fs := flag.NewFlagSet("aws-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	e := mcpx.Env{Prefix: "AWS_MCP_", Getenv: getenv}
	env, envDur, envInt := e.String, e.Duration, e.Int
	d := script.DefaultLimits
	c := &Config{}
	var version bool
	var maxSteps int
	fs.StringVar(&c.AWSCLI, "aws-cli", env("AWS_CLI", "aws"), "path to the AWS CLI v2 executable [AWS_MCP_AWS_CLI]")
	fs.StringVar(&c.Region, "region", env("REGION", ""), "default region; empty uses the CLI's own resolution (AWS_REGION, profile) [AWS_MCP_REGION]")
	fs.StringVar(&c.Profile, "profile", env("PROFILE", ""), "AWS profile of every call; no caller can choose another; empty uses the CLI's own resolution (AWS_PROFILE) [AWS_MCP_PROFILE]")
	fs.DurationVar(&c.CallTimeout, "call-timeout", envDur("CALL_TIMEOUT", 60*time.Second), "time limit for one AWS call [AWS_MCP_CALL_TIMEOUT]")
	fs.DurationVar(&c.Limits.Timeout, "script-timeout", envDur("SCRIPT_TIMEOUT", d.Timeout), "wall-time limit for one script [AWS_MCP_SCRIPT_TIMEOUT]")
	fs.IntVar(&maxSteps, "max-steps", envInt("MAX_STEPS", int(d.MaxSteps)), "Starlark execution step limit per script [AWS_MCP_MAX_STEPS]")
	fs.IntVar(&c.Limits.MaxOutputBytes, "max-output", envInt("MAX_OUTPUT", d.MaxOutputBytes), "output size limit per tool call in bytes [AWS_MCP_MAX_OUTPUT]")
	fs.IntVar(&c.Limits.MaxCalls, "max-calls", envInt("MAX_CALLS", d.MaxCalls), "AWS API call limit per script [AWS_MCP_MAX_CALLS]")
	fs.IntVar(&c.Limits.MaxConcurrency, "concurrency", envInt("CONCURRENCY", d.MaxConcurrency), "parallel AWS CLI processes (aws.batch and overall) [AWS_MCP_CONCURRENCY]")
	fs.IntVar(&c.Limits.MaxPages, "max-pages", envInt("MAX_PAGES", d.MaxPages), "default page limit for paginate [AWS_MCP_MAX_PAGES]")
	var maxBody int
	fs.IntVar(&maxBody, "max-body", envInt("MAX_BODY", 1<<20), "longest streamed response accepted, in bytes (S3 GetObject, Lambda Invoke, ...) [AWS_MCP_MAX_BODY]")
	var authRefresh string
	fs.StringVar(&authRefresh, "auth-refresh", env("AUTH_REFRESH", ""), `command that signs in again when a call fails because its credentials expired, as a JSON array, e.g. '["aws","sso","login"]'; it runs with AWS_PROFILE set to --profile when that is given, then the call is retried once; empty disables [AWS_MCP_AUTH_REFRESH]`)
	fs.DurationVar(&c.AuthRefreshTimeout, "auth-refresh-timeout", envDur("AUTH_REFRESH_TIMEOUT", 5*time.Minute), "time limit for one run of --auth-refresh (it waits for the sign-in in the browser) [AWS_MCP_AUTH_REFRESH_TIMEOUT]")
	fs.BoolVar(&version, "version", false, "print the version and exit")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: aws-mcp [flags]\n\nAn MCP server (stdio) for calling AWS APIs through the AWS CLI v2.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return nil, false, err
	}
	if fs.NArg() > 0 {
		return nil, false, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	argv, err := mcpx.Command("--auth-refresh", authRefresh)
	if err != nil {
		return nil, false, err
	}
	c.AuthRefresh = argv
	if c.AuthRefreshTimeout <= 0 {
		return nil, false, fmt.Errorf("--auth-refresh-timeout must be positive")
	}
	if maxSteps <= 0 || c.Limits.MaxOutputBytes <= 0 || c.Limits.MaxCalls <= 0 || c.Limits.MaxConcurrency <= 0 || c.Limits.MaxPages <= 0 || maxBody <= 0 {
		return nil, false, fmt.Errorf("limits must be positive")
	}
	c.Limits.MaxSteps = uint64(maxSteps)
	c.MaxBody = int64(maxBody)
	return c, version, nil
}

func defaultGetenv(k string) string { return os.Getenv(k) }
