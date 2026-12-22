package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/statiolake/aws-mcp/internal/caller"
	"github.com/statiolake/aws-mcp/internal/fakeaws"
	"github.com/statiolake/aws-mcp/internal/script"
)

func TestMain(m *testing.M) {
	if os.Getenv("AWS_MCP_TEST_SERVE") == "1" {
		// Run as the server; the aws CLI children it starts (this binary
		// again) inherit FAKE_AWS=1 and act as the fake CLI.
		os.Unsetenv("AWS_MCP_TEST_SERVE")
		os.Setenv("FAKE_AWS", "1")
		os.Exit(realMain(strings.Fields(os.Getenv("AWS_MCP_TEST_ARGS"))))
	}
	fakeaws.MaybeRun()
	os.Exit(m.Run())
}

func testConfig(t *testing.T, args ...string) *Config {
	t.Helper()
	cfg, _, err := parseConfig(args, func(string) string { return "" }, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestParseConfig(t *testing.T) {
	cfg := testConfig(t)
	if cfg.AWSCLI != "aws" || cfg.Limits.MaxCalls != script.DefaultLimits.MaxCalls {
		t.Fatalf("defaults = %+v", cfg)
	}
	cfg = testConfig(t, "--region", "eu-west-1", "--max-calls", "7", "--script-timeout", "5s")
	if cfg.Region != "eu-west-1" || cfg.Limits.MaxCalls != 7 || cfg.Limits.Timeout != 5*time.Second {
		t.Fatalf("flags = %+v", cfg)
	}
	env := map[string]string{"AWS_MCP_PROFILE": "dev", "AWS_MCP_AWS_CLI": "/opt/aws"}
	cfg, _, err := parseConfig(nil, func(k string) string { return env[k] }, io.Discard)
	if err != nil || cfg.Profile != "dev" || cfg.AWSCLI != "/opt/aws" {
		t.Fatalf("env = %+v, %v", cfg, err)
	}
	// Flags override the environment.
	cfg, _, _ = parseConfig([]string{"--profile", "prod"}, func(k string) string { return env[k] }, io.Discard)
	if cfg.Profile != "prod" {
		t.Fatal("--profile did not override env")
	}
	if _, _, err := parseConfig([]string{"--max-calls", "0"}, func(string) string { return "" }, io.Discard); err == nil {
		t.Fatal("zero limit accepted")
	}
}

func connect(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

var fakeRules = []fakeaws.Rule{
	{Service: "sts", Operation: "get-caller-identity", Stdout: map[string]any{"Account": "123456789012", "Arn": "arn:aws:iam::123456789012:user/me"}},
	{Service: "ec2", Operation: "describe-regions", Echo: true},
	{Service: "ec2", Operation: "terminate-instances", Stdout: map[string]any{"TerminatingInstances": []any{}}},
}

func fakeServer(t *testing.T, args ...string) (*mcp.ClientSession, *fakeaws.Fake) {
	t.Helper()
	f := fakeaws.New(t, fakeRules)
	cfg := testConfig(t, args...)
	backend := caller.NewCLI(caller.CLI{Path: f.Path, Env: f.Env, Region: cfg.Region, Profile: cfg.Profile, Timeout: 10 * time.Second})
	return connect(t, newServer(cfg, backend)), f
}

func TestListTools(t *testing.T) {
	cs, _ := fakeServer(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]*mcp.Tool{}
	for _, tl := range res.Tools {
		names[tl.Name] = tl
	}
	for _, n := range []string{"run_script", "call_aws", "describe_aws_operation"} {
		if names[n] == nil {
			t.Fatalf("tool %s missing; have %v", n, names)
		}
	}
	d := names["run_script"].Description
	for _, s := range []string{"aws.client", "paginate", "aws.batch", "aws.try_call", "IAM permissions", "Example"} {
		if !strings.Contains(d, s) {
			t.Errorf("run_script description lacks %q", s)
		}
	}
	for _, n := range []string{"run_script", "call_aws"} {
		a := names[n].Annotations
		if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
			t.Errorf("%s annotations = %+v", n, a)
		}
		if !strings.Contains(names[n].Description, "IAM permissions") {
			t.Errorf("%s description: %q", n, names[n].Description)
		}
	}
	if !names["describe_aws_operation"].Annotations.ReadOnlyHint {
		t.Error("describe_aws_operation not annotated read-only")
	}

	if len(res.Tools) != 3 {
		t.Fatalf("%d tools", len(res.Tools))
	}
	if _, _, err := parseConfig([]string{"--no-rds"}, func(string) string { return "" }, io.Discard); err == nil {
		t.Fatal("--no-rds still accepted")
	}
}

func TestRunScriptTool(t *testing.T) {
	cs, f := fakeServer(t, "--region", "us-east-1")
	out, isErr := callTool(t, cs, "run_script", map[string]any{
		"script": `
sts = aws.client("sts")
me = sts.get_caller_identity()
print("account", me["Account"])
r = aws.client("ec2", region="ap-northeast-1").describe_regions(AllRegions=True)
r["input"]
`,
	})
	if isErr || out != "account 123456789012\n{\"AllRegions\":true}\n" {
		t.Fatalf("out = %q (err %v)", out, isErr)
	}
	inv := f.Calls()
	if len(inv) != 2 || inv[0].Region != "us-east-1" || inv[1].Region != "ap-northeast-1" {
		t.Fatalf("invocations = %+v", inv)
	}

	// Writes are not refused by the server; IAM decides.
	out, isErr = callTool(t, cs, "run_script", map[string]any{"script": `len(aws.client("ec2").terminate_instances(InstanceIds=["i-1"])["TerminatingInstances"])`})
	if isErr || out != "0\n" {
		t.Fatalf("out = %q", out)
	}
	if len(f.Calls()) != 3 {
		t.Fatal("write did not reach the CLI")
	}

	out, isErr = callTool(t, cs, "run_script", map[string]any{"script": "x = (", "region": "eu-west-1"})
	if !isErr || !strings.Contains(out, "script.star:1") {
		t.Fatalf("syntax error out = %q", out)
	}
}

func TestCallAWSTool(t *testing.T) {
	cs, f := fakeServer(t, "--profile", "server-profile")
	out, isErr := callTool(t, cs, "call_aws", map[string]any{"service": "ec2", "operation": "DescribeRegions",
		"params": map[string]any{"RegionNames": []string{"us-east-1"}}, "region": "us-west-2"})
	var got map[string]any
	if isErr || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("out = %q", out)
	}
	if got["region"] != "us-west-2" || got["profile"] != "server-profile" {
		t.Fatalf("got = %v", got)
	}
	out, isErr = callTool(t, cs, "call_aws", map[string]any{"service": "ec2", "operation": "TerminateInstances", "params": map[string]any{"InstanceIds": []string{"i-1"}}})
	if isErr || !strings.Contains(out, "TerminatingInstances") {
		t.Fatalf("write out = %q", out)
	}
	out, isErr = callTool(t, cs, "call_aws", map[string]any{"service": "ec2", "operation": "DescribeNoSuchThing"})
	if !isErr || !strings.Contains(out, "InvalidOperation") {
		t.Fatalf("out = %q", out)
	}
	if n := len(f.Calls()); n != 2 {
		t.Fatalf("calls = %d", n)
	}
}

// TestProfileRefused: no tool takes a profile. A call that carries one is
// refused with an answer that says why and what to do, and nothing is run.
func TestProfileRefused(t *testing.T) {
	cs, f := fakeServer(t, "--profile", "server-profile")
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if b, _ := json.Marshal(tl.InputSchema); strings.Contains(strings.ToLower(string(b)), "profile") {
			t.Errorf("%s: a profile in the input schema: %s", tl.Name, b)
		}
		if strings.Contains(tl.Description, "profile=") {
			t.Errorf("%s: the description offers a profile", tl.Name)
		}
	}
	calls := map[string]map[string]any{
		"run_script":             {"script": `aws.client("sts").get_caller_identity()`},
		"call_aws":               {"service": "sts", "operation": "GetCallerIdentity"},
		"describe_aws_operation": {"service": "sts", "operation": "GetCallerIdentity"},
	}
	for tool, args := range calls {
		for _, name := range []string{"profile", "Profile", "aws_profile", "AWS_PROFILE", "--profile"} {
			for _, value := range []any{"admin", "server-profile", "", nil} {
				args[name] = value
				out, isErr := callTool(t, cs, tool, args)
				if !isErr || out != "Error: "+caller.ProfileRefused {
					t.Errorf("%s with %s=%v: %q", tool, name, value, out)
				}
				delete(args, name)
			}
		}
	}
	out, isErr := callTool(t, cs, "run_script", map[string]any{"script": `aws.client("sts", profile="admin").get_caller_identity()`})
	if !isErr || !strings.Contains(out, caller.ProfileRefused) {
		t.Errorf("aws.client(profile=...): %q", out)
	}
	if inv := f.Invocations(); len(inv) != 0 {
		t.Fatalf("a refused call started the CLI: %+v", inv)
	}

	// Without it the calls run, on the server's profile.
	for tool, args := range calls {
		if out, isErr := callTool(t, cs, tool, args); isErr {
			t.Errorf("%s: %q", tool, out)
		}
	}
	got := f.Calls()
	if len(got) != 2 || got[0].Profile != "server-profile" || got[1].Profile != "server-profile" {
		t.Fatalf("calls = %+v", got)
	}
}

// TestUnknownServiceEndToEnd drives a made-up service and operations, which
// appear in no list anywhere in the code, through every layer down to the
// (fake) CLI: names are converted generically, and every operation runs.
func TestUnknownServiceEndToEnd(t *testing.T) {
	f := fakeaws.New(t, []fakeaws.Rule{
		{Service: "quantum-ledger", Operation: "list-entanglement-proofs", Match: map[string]any{"NextToken": "p2"},
			Stdout: map[string]any{"Proofs": []any{"c"}}},
		{Service: "quantum-ledger", Operation: "list-entanglement-proofs",
			Stdout: map[string]any{"Proofs": []any{"a", "b"}, "NextToken": "p2"}},
		{Service: "quantum-ledger", Operation: "describe-qubit-array", Echo: true,
			Skeleton: map[string]any{"ArrayId": "", "IncludeCalibration": true},
			Help:     "NAME\n       describe-qubit-array -\n\nDESCRIPTION\n       Describes a qubit array.\n"},
		{Service: "quantum-ledger", Operation: "entangle-qubits", Stdout: map[string]any{"ProofId": "x"}},
		{Service: "quantum-ledger", Operation: "login", NotAPI: true},
	})
	cfg := testConfig(t)
	cs := connect(t, newServer(cfg, caller.NewCLI(caller.CLI{Path: f.Path, Env: f.Env, Timeout: 10 * time.Second})))

	out, isErr := callTool(t, cs, "run_script", map[string]any{"script": `
ql = aws.client("quantum-ledger", region="eu-north-1")
pages = ql.paginate("list_entanglement_proofs")
d = ql.describe_qubit_array(ArrayId="qa-1", IncludeCalibration=True)
[p for page in pages for p in page["Proofs"]], d["input"], d["region"]`})
	if isErr || out != `[["a","b","c"],{"ArrayId":"qa-1","IncludeCalibration":true},"eu-north-1"]`+"\n" {
		t.Fatalf("run_script = %q", out)
	}
	out, isErr = callTool(t, cs, "call_aws", map[string]any{"service": "quantum-ledger", "operation": "DescribeQubitArray",
		"params": map[string]any{"ArrayId": "qa-2"}})
	if isErr || !strings.Contains(out, `"ArrayId":"qa-2"`) {
		t.Fatalf("call_aws = %q", out)
	}
	out, isErr = callTool(t, cs, "call_aws", map[string]any{"service": "quantum-ledger", "operation": "EntangleQubits"})
	if isErr || !strings.Contains(out, `"ProofId":"x"`) {
		t.Fatalf("write = %q", out)
	}
	out, isErr = callTool(t, cs, "run_script", map[string]any{"script": `aws.client("quantum-ledger").entangle_qubits(Qubits=[1, 2])["ProofId"]`})
	if isErr || out != "x\n" {
		t.Fatalf("run_script write = %q", out)
	}
	out, isErr = callTool(t, cs, "describe_aws_operation", map[string]any{"service": "quantum-ledger", "operation": "describe_qubit_array"})
	if isErr || !strings.Contains(out, `"IncludeCalibration": true`) || !strings.Contains(out, "Describes a qubit array.") ||
		!strings.Contains(out, "aws quantum-ledger describe-qubit-array") {
		t.Fatalf("describe = %q", out)
	}
	// A command of the CLI that is not an API operation, just as new.
	for _, tool := range []string{"call_aws", "describe_aws_operation"} {
		out, isErr = callTool(t, cs, tool, map[string]any{"service": "quantum-ledger", "operation": "login"})
		if !isErr || !strings.Contains(out, "`aws quantum-ledger login` is not an API operation") {
			t.Fatalf("%s of a command that is not an API operation = %q", tool, out)
		}
	}

	var ops []string
	for _, inv := range f.Calls() {
		ops = append(ops, inv.Service+" "+inv.Operation)
	}
	got := strings.Join(ops, ",")
	if strings.Count(got, "quantum-ledger list-entanglement-proofs") != 2 || strings.Count(got, "describe-qubit-array") != 2 ||
		strings.Count(got, "entangle-qubits") != 2 || strings.Contains(got, "login") {
		t.Fatalf("invocations = %s", got)
	}
}

// TestDescriptionExamples runs the examples from the run_script description.
func TestDescriptionExamples(t *testing.T) {
	desc := runScriptDescription(testConfig(t))
	parts := strings.Split(desc, "\nExample: ")[1:]
	if len(parts) != 3 {
		t.Fatalf("%d examples", len(parts))
	}
	backend := caller.Func(func(ctx context.Context, req *caller.Request) (json.RawMessage, error) {
		switch req.Operation {
		case "describe_instances":
			return json.RawMessage(`{"Reservations":[{"Instances":[{"InstanceId":"i-1","InstanceType":"t3.micro"}]}]}`), nil
		case "list_functions":
			return json.RawMessage(`{"Functions":[{"FunctionName":"f-` + req.Region + `"}]}`), nil
		case "list_objects_v2":
			return json.RawMessage(`{"Contents":[{"Key":"a","Size":10},{"Key":"b","Size":5}]}`), nil
		case "get_bucket_tagging":
			return nil, &caller.APIError{Service: "s3", Operation: "GetBucketTagging", Code: "NoSuchTagSet", Message: "The TagSet does not exist"}
		}
		return json.RawMessage(`{}`), nil
	})
	want := []string{
		`[["i-1","t3.micro"]]`,
		`{"us-east-1":["f-us-east-1"],"eu-west-1":["f-eu-west-1"],"ap-northeast-1":["f-ap-northeast-1"]}`,
		`{"bytes":15,"tags":"NoSuchTagSet"}`,
	}
	r := &script.Runner{Caller: backend}
	for i, p := range parts {
		src := p[strings.IndexByte(p, '\n')+1:]
		res := r.Run(context.Background(), src, script.Env{})
		if res.Err != nil || strings.TrimSpace(res.Output) != want[i] {
			t.Errorf("example %d: %q, %v\n%s", i+1, res.Output, res.Err, src)
		}
	}
}

// TestStdio starts the real server binary over stdio.
func TestStdio(t *testing.T) {
	f := fakeaws.New(t, fakeRules)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "AWS_MCP_TEST_SERVE=1", "AWS_MCP_TEST_ARGS=--aws-cli "+f.Path)
	cmd.Env = append(cmd.Env, f.Env[1:]...) // rules and log; FAKE_AWS=1 is set by the server for its children
	cmd.Stderr = os.Stderr
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 3 {
		t.Fatalf("tools = %v, %v", tools, err)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "run_script", Arguments: map[string]any{
		"script": `aws.client("sts").get_caller_identity()["Account"]`}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || res.Content[0].(*mcp.TextContent).Text != "123456789012\n" {
		t.Fatalf("result = %+v", res.Content[0])
	}
}

// TestReadmeExamples runs the Python blocks of README.md against canned data.
func TestReadmeExamples(t *testing.T) {
	b, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Split(string(b), "```python\n")[1:]
	if len(blocks) < 4 {
		t.Fatalf("%d python blocks", len(blocks))
	}
	replies := map[string]string{
		"describe_instances": `{"Reservations":[{"Instances":[{"InstanceId":"i-1","InstanceType":"t3.micro"}]}]}`,
		"describe_regions":   `{"Regions":[{"RegionName":"us-east-1"},{"RegionName":"ap-northeast-1"}]}`,
		"list_users":         `{"Users":[{"UserName":"alice"},{"UserName":"bob"}],"IsTruncated":false}`,
		"get_object":         `{"Body":"{}","ContentType":"application/json"}`,
	}
	backend := caller.Func(func(ctx context.Context, req *caller.Request) (json.RawMessage, error) {
		if req.Operation == "list_mfa_devices" {
			if strings.Contains(string(req.Params), "alice") {
				return json.RawMessage(`{"MFADevices":[{"SerialNumber":"x"}]}`), nil
			}
			return json.RawMessage(`{"MFADevices":[]}`), nil
		}
		if r, ok := replies[req.Operation]; ok {
			return json.RawMessage(r), nil
		}
		return nil, &caller.APIError{Code: "Unexpected", Message: req.Operation}
	})
	want := []string{`[["i-1","t3.micro"]]`, `{"us-east-1":1,"ap-northeast-1":1}`, `["bob"]`, `{}`}
	r := &script.Runner{Caller: backend}
	for i, blk := range blocks[:4] {
		src := blk[:strings.Index(blk, "```")]
		res := r.Run(context.Background(), src, script.Env{})
		if res.Err != nil || strings.TrimSpace(res.Output) != want[i] {
			t.Errorf("README example %d: %q, %v\n%s", i+1, res.Output, res.Err, src)
		}
	}
}

func TestAuthRefreshConfig(t *testing.T) {
	cfg := testConfig(t)
	if cfg.AuthRefresh != nil || cfg.AuthRefreshTimeout != 5*time.Minute {
		t.Fatalf("defaults = %q, %v", cfg.AuthRefresh, cfg.AuthRefreshTimeout)
	}
	cfg = testConfig(t, "--auth-refresh", `["aws","sso","login"]`, "--auth-refresh-timeout", "2m")
	if strings.Join(cfg.AuthRefresh, " ") != "aws sso login" || cfg.AuthRefreshTimeout != 2*time.Minute {
		t.Fatalf("flags = %q, %v", cfg.AuthRefresh, cfg.AuthRefreshTimeout)
	}
	env := map[string]string{"AWS_MCP_AUTH_REFRESH": `["aws","sso","login","--profile","my-sso-profile"]`}
	cfg, _, err := parseConfig(nil, func(k string) string { return env[k] }, io.Discard)
	if err != nil || len(cfg.AuthRefresh) != 5 {
		t.Fatalf("env = %q, %v", cfg.AuthRefresh, err)
	}
	for _, bad := range []string{"aws sso login", `[]`, `[""]`, `{"a":1}`, `[1]`} {
		if _, _, err := parseConfig([]string{"--auth-refresh", bad}, func(string) string { return "" }, io.Discard); err == nil || !strings.Contains(err.Error(), "JSON array") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

// TestStdioAuthRefresh signs in again over the real stdio transport with a
// refresh command that prints to stdout: its output must not reach the MCP
// channel.
func TestStdioAuthRefresh(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "signed-in")
	f := fakeaws.New(t, []fakeaws.Rule{
		{Service: "sts", Operation: "get-caller-identity", UnlessFile: marker, Exit: 255,
			Stderr: "\nThe SSO session associated with this profile has expired or is otherwise invalid. To refresh this SSO session run aws sso login with the corresponding profile.\n"},
		{Service: "sts", Operation: "get-caller-identity", Stdout: map[string]any{"Account": "123456789012"}},
		{Service: "sso", Operation: "login", Touch: marker, Stdout: map[string]any{"not": "MCP"}},
	})
	cmd := exec.Command(os.Args[0])
	refresh, _ := json.Marshal([]string{f.Path, "sso", "login"})
	cmd.Env = append(os.Environ(), "AWS_MCP_TEST_SERVE=1", "AWS_MCP_TEST_ARGS=--aws-cli "+f.Path, "AWS_MCP_AUTH_REFRESH="+string(refresh))
	cmd.Env = append(cmd.Env, f.Env[1:]...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "call_aws", Arguments: map[string]any{"service": "sts", "operation": "GetCallerIdentity"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "123456789012") {
		t.Fatalf("result = %+v", res.Content[0])
	}
	cs.Close()
	if !strings.Contains(stderr.String(), `"not": "MCP"`) {
		t.Fatalf("refresh output not on stderr: %q", stderr.String())
	}
}

// TestStdioStop: a server told to stop ends the calls it runs, with their aws
// processes and files.
func TestStdioStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM")
	}
	f := fakeaws.New(t, []fakeaws.Rule{{Service: "s3api", Operation: "get-object", Body: []byte("x"), Endless: true}})
	tmp := t.TempDir()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "AWS_MCP_TEST_SERVE=1", "AWS_MCP_TEST_ARGS=--max-body 1000000000 --aws-cli "+f.Path, "TMPDIR="+tmp)
	cmd.Env = append(cmd.Env, f.Env[1:]...)
	cmd.Stderr = os.Stderr
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	go cs.CallTool(ctx, &mcp.CallToolParams{Name: "call_aws", Arguments: map[string]any{
		"service": "s3", "operation": "GetObject", "params": map[string]any{"Bucket": "b", "Key": "k"}}})
	running := func() bool {
		files, _ := filepath.Glob(filepath.Join(tmp, "*", "*"))
		return len(files) > 0
	}
	for !running() {
		if ctx.Err() != nil {
			t.Fatal("the call did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the server waits for the call")
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}
