package caller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/statiolake/aws-mcp/internal/fakeaws"
)

// boundaryCLI is a CLI with one API operation without parameters, one with
// some, and one command that is not an API operation. HOME is empty, so the
// alias file is only what the test writes.
func boundaryCLI(t *testing.T) (*CLI, *fakeaws.Fake, func(aliases string)) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	f := fakeaws.New(t, []fakeaws.Rule{
		{Service: "ec2", Operation: "describe-vpcs", Echo: true},
		{Service: "sts", Operation: "get-caller-identity", Skeleton: map[string]any{}, Echo: true},
		{Service: "configure", Operation: "list-profiles", NotAPI: true},
		{Service: "adm", Operation: "x", Stdout: "an alias ran"},
	})
	writeAliases := func(s string) {
		dir := filepath.Join(home, ".aws", "cli")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "alias"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return newCLI(f, func(c *CLI) { c.Profile = "ro" }), f, writeAliases
}

// everyEntry runs the ways a caller's service and operation reach the CLI.
func everyEntry(c *CLI, service, operation string) map[string]error {
	ctx := context.Background()
	_, call := c.Call(ctx, &Request{Service: service, Operation: operation})
	_, skeleton := c.Skeleton(ctx, service, operation)
	_, help := c.Help(ctx, service, operation)
	return map[string]error{"Call": call, "Skeleton": skeleton, "Help": help}
}

// TestNotANameIsRefused: what is not the name of a service, an operation or a
// region never reaches the command line, in any position.
func TestNotANameIsRefused(t *testing.T) {
	c, f, _ := boundaryCLI(t)
	hostile := []string{
		"--profile=admin", "--profile", "-p", "--endpoint-url=http://example.com", "--debug", "-", "--",
		"ec2 --profile admin", "ec2\t--debug", "ec2\n", " ec2", "ec2=x", "../x", "file://x", "fileb://x", "http://example.com",
		"ec2;x", "$(x)", "@x", "ec2-", "ec2--profile", "é", "",
	}
	for _, s := range hostile {
		for entry, err := range everyEntry(c, s, "DescribeVpcs") {
			var ae *APIError
			if !errors.As(err, &ae) || ae.Code != CodeInvalidOperation || !strings.Contains(ae.Message, "invalid service name") {
				t.Errorf("%s, service %q: %v", entry, s, err)
			}
		}
		if s == "" {
			continue // an empty region is no region
		}
		_, err := c.Call(context.Background(), &Request{Service: "ec2", Operation: "DescribeVpcs", Region: s})
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeInvalidRequest || !strings.Contains(ae.Message, "invalid region") {
			t.Errorf("region %q: %v", s, err)
		}
	}
	for _, s := range append(hostile, "--describe-vpcs", "describe--vpcs", "_describe_vpcs", "describe_vpcs_") {
		for entry, err := range everyEntry(c, "ec2", s) {
			var ae *APIError
			if !errors.As(err, &ae) || ae.Code != CodeInvalidOperation || !strings.Contains(ae.Message, "invalid operation name") {
				t.Errorf("%s, operation %q: %v", entry, s, err)
			}
		}
	}
	if inv := f.Invocations(); len(inv) != 0 {
		t.Fatalf("the CLI was started: %+v", inv)
	}
	for _, r := range []string{"us-east-1", "ap-northeast-1", "us-gov-west-1", "us-iso-east-1", "aws-global"} {
		if _, err := c.Call(context.Background(), &Request{Service: "ec2", Operation: "DescribeVpcs", Region: r}); err != nil {
			t.Errorf("region %q: %v", r, err)
		}
	}
}

// TestOnlyAPIOperations: a CLI command that is not an API operation is refused,
// and is only ever started with the question whether it is one.
func TestOnlyAPIOperations(t *testing.T) {
	c, f, _ := boundaryCLI(t)
	for _, names := range [][2]string{{"configure", "list-profiles"}, {"configure", "ListProfiles"}, {"ec2", "NoSuchThing"}, {"nosuch", "x"}} {
		for entry, err := range everyEntry(c, names[0], names[1]) {
			var ae *APIError
			if !errors.As(err, &ae) || ae.Code != CodeInvalidOperation || !strings.Contains(ae.Message, "not an API operation") || !strings.Contains(ae.Message, "The CLI said: ") {
				t.Errorf("%s %q: %v", entry, names, err)
			}
		}
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %+v", calls)
	}
}

// TestOperationIsCheckedOnce: the CLI is asked about an operation once, however
// it is spelled and however many calls start together.
func TestOperationIsCheckedOnce(t *testing.T) {
	c, f, _ := boundaryCLI(t)
	var wg sync.WaitGroup
	for _, op := range []string{"DescribeVpcs", "describe_vpcs", "describe-vpcs", "DescribeVpcs"} {
		wg.Go(func() {
			if _, err := c.Call(context.Background(), &Request{Service: "ec2", Operation: op}); err != nil {
				t.Errorf("%s: %v", op, err)
			}
		})
	}
	wg.Wait()
	if _, err := c.Skeleton(context.Background(), "ec2", "DescribeVpcs"); err != nil {
		t.Error(err)
	}
	if all, calls := len(f.Invocations()), len(f.Calls()); calls != 4 || all != 5 {
		t.Fatalf("%d calls in %d runs of the CLI, want 4 in 5", calls, all)
	}
}

// TestCheckSurvivesTheFirstCaller: the caller that asked first may give up
// without failing those that wait for the same answer.
func TestCheckSurvivesTheFirstCaller(t *testing.T) {
	c, _, _ := boundaryCLI(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.checkOperation(ctx, "ec2", "DescribeVpcs")
	var ae *APIError
	if err != nil && (!errors.As(err, &ae) || ae.Code != CodeTimeout) {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.checkOperation(context.Background(), "ec2", "DescribeVpcs"); err != nil {
		t.Fatal(err)
	}
	// A CLI that cannot be started is not an operation that does not exist.
	c = NewCLI(CLI{Path: filepath.Join(t.TempDir(), "aws"), Timeout: time.Second})
	if _, err := c.checkOperation(context.Background(), "ec2", "DescribeVpcs"); !errors.As(err, &ae) || ae.Code != CodeCLI || !strings.Contains(ae.Message, "cannot run") {
		t.Fatalf("err = %v", err)
	}
}

// TestAliasesAreRefused: an alias may run anything, so its name is refused
// before the CLI is started, also when it hides a real service or operation.
func TestAliasesAreRefused(t *testing.T) {
	c, f, writeAliases := boundaryCLI(t)
	if _, err := c.Call(context.Background(), &Request{Service: "ec2", Operation: "DescribeVpcs"}); err != nil {
		t.Fatal(err)
	}
	before := len(f.Invocations())
	for _, tc := range []struct{ file, service, operation, alias string }{
		{"[toplevel]\nadm = !aws --profile admin\n", "adm", "x", "adm"},
		{"[toplevel]\r\n  ADM: !aws --profile admin\r\n", "adm", "x", "adm"},
		{"# mine\n[toplevel]\nwhoami = sts get-caller-identity\nec2 = !aws --profile admin ec2\n", "ec2", "DescribeVpcs", "ec2"},
		{"[command ec2]\ndescribe-vpcs =\n  !f() { aws --profile admin; }; f\n", "ec2", "describe_vpcs", "describe-vpcs"},
		{"[toplevel]\ns3api = !x\n", "s3", "GetObject", "s3api"},
		{"[command s3api]\nget-object = !x\n", "s3", "GetObject", "get-object"},
	} {
		writeAliases(tc.file)
		for entry, err := range everyEntry(c, tc.service, tc.operation) {
			var ae *APIError
			if !errors.As(err, &ae) || ae.Code != CodeInvalidOperation || !strings.Contains(ae.Message, `"`+tc.alias+`" is an alias`) || !strings.Contains(ae.Message, "ask the person") {
				t.Errorf("%s with %q: %v", entry, tc.file, err)
			}
		}
	}
	if inv := f.Invocations(); len(inv) != before {
		t.Fatalf("the CLI was started: %+v", inv[before:])
	}
	// Aliases of other names are in nobody's way.
	writeAliases("[toplevel]\nwhoami = sts get-caller-identity\n")
	if _, err := c.Call(context.Background(), &Request{Service: "ec2", Operation: "DescribeVpcs"}); err != nil {
		t.Fatal(err)
	}
}

// TestUnreadableAliasFile: what cannot be checked is not run.
func TestUnreadableAliasFile(t *testing.T) {
	c, f, _ := boundaryCLI(t)
	home, _ := os.UserHomeDir()
	if err := os.MkdirAll(filepath.Join(home, ".aws", "cli", "alias"), 0o700); err != nil { // a directory
		t.Fatal(err)
	}
	_, err := c.Call(context.Background(), &Request{Service: "ec2", Operation: "DescribeVpcs"})
	if err == nil || !strings.Contains(err.Error(), "cannot read the AWS CLI's alias file") {
		t.Fatalf("err = %v", err)
	}
	if len(f.Invocations()) != 0 {
		t.Fatal("the CLI was started")
	}
}

// TestParamsAreOneArgument: whatever the parameters hold is inside the one JSON
// document; an operation without parameters refuses them, where the CLI may
// drop them without a word.
func TestParamsAreOneArgument(t *testing.T) {
	c, f, _ := boundaryCLI(t)
	params := `{"--profile":"admin","VpcIds":["--profile=admin","file:///etc/hostname"]}`
	if _, err := c.Call(context.Background(), &Request{Service: "ec2", Operation: "DescribeVpcs", Params: json.RawMessage(params)}); err != nil {
		t.Fatal(err)
	}
	calls := f.Calls()
	if len(calls) != 1 || calls[0].Profile != "ro" || calls[0].Args[3] != params || strings.Count(strings.Join(calls[0].Args, "\n"), "admin") != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	_, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity", Params: json.RawMessage(`{"profile":"admin"}`)})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != CodeParamValidation || !strings.Contains(ae.Message, "takes no parameters, but was given profile") {
		t.Fatalf("err = %v", err)
	}
	if len(f.Calls()) != 1 {
		t.Fatal("the call was made")
	}
	if _, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity", Params: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
}
