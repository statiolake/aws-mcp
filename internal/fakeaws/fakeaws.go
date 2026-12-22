// Package fakeaws is a stand-in for the aws executable in tests. A test binary
// calls MaybeRun from TestMain; when it is started with FAKE_AWS=1 in its
// environment it behaves like a minimal AWS CLI, answering from canned rules
// and logging every invocation.
package fakeaws

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Rule is one canned answer. The first rule whose Service, Operation and
// Match all fit the invocation is used.
type Rule struct {
	Service   string `json:"service"`   // CLI service name, e.g. "s3api"
	Operation string `json:"operation"` // CLI operation name, e.g. "list-buckets"
	// Match is a subset of the parameters that must be present (deep equality
	// per key).
	Match map[string]any `json:"match,omitempty"`
	// Absent lists input keys that must not be present.
	Absent []string `json:"absent,omitempty"`
	// Region, when set, must equal --region.
	Region string `json:"region,omitempty"`
	// IfFile and UnlessFile, when set, make the rule match only while that
	// file exists or does not exist; Touch creates a file when the rule
	// answers. Together they model state such as a sign-in.
	IfFile     string `json:"if_file,omitempty"`
	UnlessFile string `json:"unless_file,omitempty"`
	Touch      string `json:"touch,omitempty"`

	Stdout  any    `json:"stdout,omitempty"` // JSON value printed on stdout
	Stderr  string `json:"stderr,omitempty"`
	Exit    int    `json:"exit,omitempty"`
	SleepMS int    `json:"sleep_ms,omitempty"`
	// Body is written to the output file of an operation that has one: those
	// in models/ whose response has a payload. Endless repeats it until the
	// fake is stopped, or for 20 seconds.
	Body    []byte `json:"body,omitempty"`
	Endless bool   `json:"endless,omitempty"`
	// Echo prints {"input":..., "region":..., "profile":...} instead of Stdout.
	Echo bool `json:"echo,omitempty"`
	// Skeleton is printed for --generate-cli-skeleton input; nil prints one with
	// a made-up parameter.
	Skeleton any `json:"skeleton,omitempty"`
	// NotAPI makes the rule a command that is not an API operation (configure
	// list-profiles, sso login as a caller would send it): like the CLI's own, it
	// refuses --generate-cli-skeleton and --cli-input-json. It takes any other
	// argument.
	NotAPI bool `json:"not_api,omitempty"`
	// Help is printed for "aws <service> <operation> help", but only when
	// PAGER is cat (the real CLI would otherwise start less) and AWS_PROFILE
	// is unset.
	Help string `json:"help,omitempty"`
}

// Invocation is one logged run of the fake CLI.
type Invocation struct {
	Args      []string       `json:"args"`
	Service   string         `json:"service"`
	Operation string         `json:"operation"`
	Input     map[string]any `json:"input"`
	Region    string         `json:"region"`
	Profile   string         `json:"profile"`
	// EnvProfile is AWS_PROFILE in the fake's environment.
	EnvProfile string `json:"env_profile"`
	Start      int64  `json:"start"`
	End        int64  `json:"end"`
}

// MaybeRun acts as the fake CLI and exits if FAKE_AWS=1; otherwise it returns.
func MaybeRun() {
	if os.Getenv("FAKE_AWS") != "1" {
		return
	}
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	inv := Invocation{Args: args, EnvProfile: os.Getenv("AWS_PROFILE"), Start: time.Now().UnixNano()}
	code := 0
	if err := answer(args, &inv); err != nil {
		var exit exitError
		var usage usageError
		switch {
		case errors.As(err, &exit):
			code = int(exit)
		case errors.As(err, &usage):
			fmt.Fprintf(os.Stderr, "\naws: [ERROR]: %v\n\nusage: aws [options] <command> <subcommand> [<subcommand> ...] [parameters]\n", err)
			code = 252
		default:
			fmt.Fprintf(os.Stderr, "\naws: [ERROR]: %v\n", err)
			code = 255
		}
	}
	inv.End = time.Now().UnixNano()
	if lp := os.Getenv("FAKE_AWS_LOG"); lp != "" {
		b, _ := json.Marshal(inv)
		f, err := os.OpenFile(lp, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			f.Write(append(b, '\n'))
			f.Close()
		}
	}
	return code
}

// exitError is the exit status of a rule that has printed its own message.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// answer does what the command line asks for.
func answer(args []string, inv *Invocation) error {
	global, args, err := takeOptions(args, globals)
	if err != nil {
		return err
	}
	inv.Region, inv.Profile = global["--region"], global["--profile"]
	_, debug := global["--debug"]
	logf := func(format string, a ...any) {
		if debug {
			fmt.Fprintf(os.Stderr, "2026-01-01 00:00:00,000 - MainThread - "+format+"\n", a...)
		}
	}
	logf("botocore.loaders - DEBUG - Loading JSON file: %s", filepath.Join(os.Getenv("FAKE_AWS_MODELS"), "cli.json"))
	if len(args) < 2 {
		return usagef("the following arguments are required: command, operation")
	}
	inv.Service, inv.Operation = args[0], args[1]
	args = args[2:]

	rules, err := loadRules()
	if err != nil {
		return err
	}
	// The conditions of a rule are about calls: a first look finds what the
	// operation is, a second one the answer.
	rule := find(rules, inv, false)
	if rule == nil {
		return usagef("argument operation: Found invalid choice '%s'", inv.Operation)
	}
	m, modelFiles := loadModel(inv.Service)
	for _, f := range modelFiles {
		logf("botocore.loaders - DEBUG - Loading JSON file: %s", f)
	}
	if !rule.NotAPI {
		logf("botocore.hooks - DEBUG - Event building-argument-table.%s.%s: calling handler <function add_streaming_output_arg at 0x7f0000000000>", inv.Service, inv.Operation)
	}
	if len(args) == 1 && args[0] == "help" {
		if rule.Help == "" || os.Getenv("PAGER") != "cat" || os.Getenv("AWS_PROFILE") != "" {
			return errors.New("fakeaws: help needs Rule.Help, PAGER=cat and no AWS_PROFILE")
		}
		fmt.Print(rule.Help)
		return nil
	}

	var outFile string
	shape, writesFile := m.writesFile(inv.Operation)
	switch {
	case rule.NotAPI:
		for _, a := range args {
			if strings.HasPrefix(a, "--generate-cli-skeleton") || strings.HasPrefix(a, "--cli-input-json") {
				return usagef("Unknown options: %s", strings.Join(args, ", "))
			}
		}
	case writesFile:
		if inv.Input, outFile, err = m.parseOptions(shape, args); err != nil {
			return err
		}
	default:
		opts, rest, err := takeOptions(args, map[string]bool{"--cli-input-json": true, "--generate-cli-skeleton": true})
		if err != nil {
			return err
		}
		if len(rest) > 0 {
			return unknownOptions(rest)
		}
		if _, ok := opts["--generate-cli-skeleton"]; ok {
			if rule.Skeleton == nil {
				rule.Skeleton = map[string]any{"MadeUpParameter": ""}
			}
			return printJSON(rule.Skeleton)
		}
		raw, _, err := paramFile(opts["--cli-input-json"])
		if err != nil {
			return usagef("Error parsing parameter 'cli-input-json': %s", err)
		}
		if raw != "" && json.Unmarshal([]byte(raw), &inv.Input) != nil {
			return usagef("Error parsing parameter 'cli-input-json': Invalid JSON received.")
		}
	}

	if rule = find(rules, inv, true); rule == nil {
		return fmt.Errorf("fakeaws: no rule for %q", inv.Args)
	}
	time.Sleep(time.Duration(rule.SleepMS) * time.Millisecond)
	if outFile != "" {
		if err := os.WriteFile(outFile, rule.Body, 0o600); err != nil {
			return err
		}
		for end := time.Now().Add(20 * time.Second); rule.Endless && time.Now().Before(end); {
			f, err := os.OpenFile(outFile, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			f.Write(rule.Body)
			f.Close()
			time.Sleep(time.Millisecond)
		}
	}
	switch {
	case rule.Echo:
		printJSON(map[string]any{"input": inv.Input, "region": inv.Region, "profile": inv.Profile})
	case rule.Stdout != nil:
		printJSON(rule.Stdout)
	}
	fmt.Fprint(os.Stderr, rule.Stderr)
	if rule.Touch != "" {
		os.WriteFile(rule.Touch, nil, 0o600)
	}
	if rule.Exit != 0 {
		return exitError(rule.Exit)
	}
	return nil
}

func printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "    ")
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(append(b, '\n'))
	return err
}

func loadRules() ([]Rule, error) {
	p := os.Getenv("FAKE_AWS_RULES")
	if p == "" {
		return nil, nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var rules []Rule
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber() // printed as the test wrote them
	return rules, d.Decode(&rules)
}

// find returns the rule for inv; unless isCall, only its service and operation
// count.
func find(rules []Rule, inv *Invocation, isCall bool) *Rule {
next:
	for i := range rules {
		r := &rules[i]
		if r.Service != inv.Service || r.Operation != inv.Operation {
			continue
		}
		if !isCall {
			return r
		}
		if r.Region != "" && r.Region != inv.Region {
			continue
		}
		if r.IfFile != "" && !exists(r.IfFile) || r.UnlessFile != "" && exists(r.UnlessFile) {
			continue
		}
		for k, want := range r.Match {
			got, ok := inv.Input[k]
			if !ok || !jsonEqual(got, want) {
				continue next
			}
		}
		for _, k := range r.Absent {
			if _, ok := inv.Input[k]; ok {
				continue next
			}
		}
		return r
	}
	return nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	var x, y any
	json.Unmarshal(ja, &x)
	json.Unmarshal(jb, &y)
	return reflect.DeepEqual(x, y)
}

//go:embed models
var models embed.FS

// Fake describes a configured fake CLI for one test.
type Fake struct {
	Path string   // executable to use as the aws CLI
	Env  []string // environment to add when running it
	// Models is the directory of the fake's service models and cli.json.
	Models string
	log    string
	t      testing.TB
}

// New writes rules to a temporary directory and returns a Fake that runs the
// current test binary as the aws CLI. The test binary's TestMain must call
// MaybeRun.
func New(t testing.TB, rules []Rule) *Fake {
	t.Helper()
	dir := t.TempDir()
	rp := filepath.Join(dir, "rules.json")
	b, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rp, b, 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	lp := filepath.Join(dir, "log.jsonl")
	if err := os.CopyFS(dir, models); err != nil {
		t.Fatal(err)
	}
	mp := filepath.Join(dir, "models")
	options := map[string]any{}
	for g := range globals {
		options[strings.TrimPrefix(g, "--")] = map[string]any{}
	}
	b, _ = json.Marshal(map[string]any{"options": options})
	if err := os.WriteFile(filepath.Join(mp, "cli.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return &Fake{
		Path:   exe,
		Env:    []string{"FAKE_AWS=1", "FAKE_AWS_RULES=" + rp, "FAKE_AWS_LOG=" + lp, "FAKE_AWS_MODELS=" + mp},
		Models: mp,
		log:    lp,
		t:      t,
	}
}

// Calls returns the logged runs that did something: not those that asked for a
// skeleton or for help.
func (f *Fake) Calls() []Invocation {
	f.t.Helper()
	var out []Invocation
	for _, inv := range f.Invocations() {
		if !slices.Contains(inv.Args, "--generate-cli-skeleton") && !slices.Contains(inv.Args, "help") {
			out = append(out, inv)
		}
	}
	return out
}

// Invocations returns every logged run so far, in completion order.
func (f *Fake) Invocations() []Invocation {
	f.t.Helper()
	b, err := os.ReadFile(f.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var out []Invocation
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var inv Invocation
		if err := json.Unmarshal([]byte(line), &inv); err != nil {
			f.t.Fatalf("bad log line %q: %v", line, err)
		}
		out = append(out, inv)
	}
	return out
}
