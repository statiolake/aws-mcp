package caller

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/statiolake/aws-mcp/internal/fakeaws"
)

func TestIsExpiredCredentials(t *testing.T) {
	expired := []string{
		"\nError loading SSO Token: Token for my-sso-session does not exist\n",
		"\nError when retrieving token from sso: Token has expired and refresh failed\n",
		"\nThe SSO session associated with this profile has expired or is otherwise invalid. To refresh this SSO session run aws sso login with the corresponding profile.\n",
		"\nYour session has expired or credentials have changed. Please reauthenticate using 'aws login'.\n",
		"\nError loading login session token: Token for my-profile does not exist\n",
		"\nAn error occurred (ExpiredToken) when calling the GetCallerIdentity operation: The security token included in the request is expired\n",
		"\nAn error occurred (ExpiredTokenException) when calling the ListFunctions operation: The security token included in the request is expired\n",
		"\nAn error occurred (InvalidGrantException) when calling the CreateToken operation: \n",
	}
	notExpired := []string{
		"\nAn error occurred (AccessDenied) when calling the ListBuckets operation: Access Denied\n",
		"\nAn error occurred (AccessDeniedException) when calling the ListFunctions operation: User is not authorized\n",
		"\nAn error occurred (Throttling) when calling the DescribeInstances operation (reached max retries: 2): Rate exceeded\n",
		"\nAn error occurred (RequestExpired) when calling the DescribeInstances operation: Request has expired.\n",
		"\nAn error occurred (InvalidClientTokenId) when calling the GetCallerIdentity operation: The security token included in the request is invalid.\n",
		"\nAn error occurred (InvalidGrantException) when calling the SomethingElse operation: x\n",
		"\nUnable to locate credentials. You can configure credentials by running \"aws configure\".\n",
		"\nThe config profile (my-sso-profile) could not be found\n",
		"\nParameter validation failed:\nUnknown parameter in input: \"Foo\"\n",
	}
	for _, s := range expired {
		if !IsExpiredCredentials(ParseCLIError(s)) {
			t.Errorf("not detected as expired: %q", s)
		}
	}
	for _, s := range notExpired {
		if IsExpiredCredentials(ParseCLIError(s)) {
			t.Errorf("detected as expired: %q", s)
		}
	}
	if IsExpiredCredentials(errors.New("Token has expired and refresh failed")) || IsExpiredCredentials(nil) {
		t.Error("non-APIError detected as expired")
	}
}

const ssoExpired = "\nError when retrieving token from sso: Token has expired and refresh failed\n"

// signInFake models a sign-in: sts get-caller-identity fails as expired until
// the refresh command ("sso login", the fake again) creates the marker file.
func signInFake(t *testing.T, login fakeaws.Rule) (*fakeaws.Fake, string) {
	marker := filepath.Join(t.TempDir(), "signed-in")
	login.Service, login.Operation = "sso", "login"
	if login.Touch == "-" {
		login.Touch = ""
	} else {
		login.Touch = marker
	}
	f := fakeaws.New(t, []fakeaws.Rule{
		{Service: "sts", Operation: "get-caller-identity", UnlessFile: marker, Exit: 255, Stderr: ssoExpired},
		{Service: "sts", Operation: "get-caller-identity", Stdout: map[string]any{"Account": "123456789012"}},
		{Service: "iam", Operation: "list-users", Exit: 254,
			Stderr: "\nAn error occurred (AccessDenied) when calling the ListUsers operation: not authorized\n"},
		login,
	})
	return f, marker
}

func refreshCLI(f *fakeaws.Fake, out *syncBuffer, mod func(*CLI)) *CLI {
	return newCLI(f, func(c *CLI) {
		c.AuthRefresh = []string{f.Path, "sso", "login"}
		c.AuthRefreshOutput = out
		c.Profile = "my-sso-profile"
		if mod != nil {
			mod(c)
		}
	})
}

// checked has the operation of signInFake checked, so that a test with a time
// limit measures only what follows.
func checked(t *testing.T, c *CLI) *CLI {
	t.Helper()
	if _, err := c.checkOperation(context.Background(), "sts", "GetCallerIdentity"); err != nil {
		t.Fatal(err)
	}
	return c
}

func count(f *fakeaws.Fake) (calls, logins int, loginProfiles []string) {
	for _, inv := range f.Calls() {
		if inv.Service == "sso" {
			logins++
			loginProfiles = append(loginProfiles, inv.EnvProfile)
		} else {
			calls++
		}
	}
	return
}

func TestRefreshAndRetryOnce(t *testing.T) {
	f, _ := signInFake(t, fakeaws.Rule{Stdout: map[string]any{"printed": "on stdout"}})
	var out syncBuffer
	c := refreshCLI(f, &out, nil)
	res, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"})
	if err != nil || !strings.Contains(string(res), "123456789012") {
		t.Fatalf("res = %s, err = %v", res, err)
	}
	calls, logins, profiles := count(f)
	if calls != 2 || logins != 1 || profiles[0] != "my-sso-profile" {
		t.Fatalf("calls = %d, logins = %d, profiles = %q", calls, logins, profiles)
	}
	// The command's stdout went to the output writer, not into the result.
	if !strings.Contains(out.String(), "on stdout") || !strings.Contains(out.String(), "credentials expired; running") {
		t.Fatalf("output = %q", out.String())
	}
	// Signed in now: no further refresh.
	if _, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"}); err != nil {
		t.Fatal(err)
	}
	if _, logins, _ := count(f); logins != 1 {
		t.Fatalf("logins = %d", logins)
	}
}

// TestRefreshLeavesTheEnvironmentsProfile: a server without --profile leaves
// AWS_PROFILE as it was started with, for the calls and for the sign-in.
func TestRefreshLeavesTheEnvironmentsProfile(t *testing.T) {
	t.Setenv("AWS_PROFILE", "from-environment")
	f, _ := signInFake(t, fakeaws.Rule{})
	var out syncBuffer
	c := refreshCLI(f, &out, func(c *CLI) { c.Profile = "" })
	if _, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"}); err != nil {
		t.Fatal(err)
	}
	for _, inv := range f.Calls() {
		if inv.EnvProfile != "from-environment" || inv.Profile != "" {
			t.Errorf("%s: AWS_PROFILE = %q, --profile = %q", inv.Service, inv.EnvProfile, inv.Profile)
		}
	}
}

func TestRefreshSharedAcrossConcurrentFailures(t *testing.T) {
	f, _ := signInFake(t, fakeaws.Rule{SleepMS: 500})
	var out syncBuffer
	c := refreshCLI(f, &out, nil)
	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("call %d: %v", i, err)
		}
	}
	if calls, logins, _ := count(f); logins != 1 || calls != 2*n {
		t.Fatalf("calls = %d, logins = %d", calls, logins)
	}
}

func TestNoRefreshOnOtherErrors(t *testing.T) {
	f, _ := signInFake(t, fakeaws.Rule{})
	var out syncBuffer
	c := refreshCLI(f, &out, nil)
	_, err := c.Call(context.Background(), &Request{Service: "iam", Operation: "ListUsers"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "AccessDenied" || strings.Contains(ae.Message, "sign") {
		t.Fatalf("err = %v", err)
	}
	if calls, logins, _ := count(f); calls != 1 || logins != 0 {
		t.Fatalf("calls = %d, logins = %d", calls, logins)
	}
}

func TestRefreshFailure(t *testing.T) {
	f, _ := signInFake(t, fakeaws.Rule{Exit: 1, Touch: "-", Stderr: "Open https://device.sso.example.com/ and enter the code ABCD-EFGH\nsign-in was cancelled\n"})
	var out syncBuffer
	c := refreshCLI(f, &out, nil)
	errs := make([]error, 3)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeNoCredentials {
			t.Fatalf("err = %v", err)
		}
		for _, s := range []string{"Token has expired", "sign-in command `" + f.Path + " sso login` (with AWS_PROFILE=my-sso-profile) failed (exit status 1)",
			"Run it yourself in a terminal (AWS_PROFILE=my-sso-profile " + f.Path + " sso login), then retry", "sign-in was cancelled"} {
			if !strings.Contains(ae.Message, s) {
				t.Errorf("message lacks %q:\n%s", s, ae.Message)
			}
		}
	}
	// One failed sign-in for all of them, and no retries.
	if calls, logins, _ := count(f); calls != 3 || logins != 1 {
		t.Fatalf("calls = %d, logins = %d", calls, logins)
	}
	// A later call tries again.
	c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"})
	if _, logins, _ := count(f); logins != 2 {
		t.Fatalf("logins = %d", logins)
	}
}

func TestStillExpiredAfterRefresh(t *testing.T) {
	f, _ := signInFake(t, fakeaws.Rule{Touch: "-"}) // succeeds but signs nothing in
	var out syncBuffer
	c := refreshCLI(f, &out, nil)
	_, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"})
	if err == nil || !strings.Contains(err.Error(), "still expired after") || !strings.Contains(err.Error(), "AWS_PROFILE=my-sso-profile") {
		t.Fatalf("err = %v", err)
	}
	if calls, logins, profiles := count(f); calls != 2 || logins != 1 || profiles[0] != "my-sso-profile" {
		t.Fatalf("calls = %d, logins = %d, %q", calls, logins, profiles)
	}
}

func TestRefreshTimeout(t *testing.T) {
	f, _ := signInFake(t, fakeaws.Rule{SleepMS: 5000})
	var out syncBuffer
	c := checked(t, refreshCLI(f, &out, func(c *CLI) { c.AuthRefreshTimeout = 300 * time.Millisecond }))
	start := time.Now()
	_, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"})
	if err == nil || !strings.Contains(err.Error(), "did not finish within 300ms") || !strings.Contains(err.Error(), "Run it yourself") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}

func TestCallerGivesUpWhileSigningIn(t *testing.T) {
	f, marker := signInFake(t, fakeaws.Rule{SleepMS: 1500})
	var out syncBuffer
	c := checked(t, refreshCLI(f, &out, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	_, err := c.Call(ctx, &Request{Service: "sts", Operation: "GetCallerIdentity"})
	if err == nil || !strings.Contains(err.Error(), "still running") || !strings.Contains(err.Error(), "Finish signing in, then retry") {
		t.Fatalf("err = %v", err)
	}
	// The sign-in goes on without the caller; the next call joins or reuses it.
	if _, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"}); err != nil {
		t.Fatal(err)
	}
	if _, logins, _ := count(f); logins != 1 || !fileExists(marker) {
		t.Fatalf("logins = %d", logins)
	}
}

func TestExpiredWithoutRefreshSaysHow(t *testing.T) {
	f, _ := signInFake(t, fakeaws.Rule{})
	c := newCLI(f, func(c *CLI) { c.Profile = "my-sso-profile" })
	_, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"})
	if err == nil || !strings.Contains(err.Error(), "aws sso login --profile my-sso-profile") || !strings.Contains(err.Error(), "--auth-refresh") {
		t.Fatalf("err = %v", err)
	}
	if calls, logins, _ := count(f); calls != 1 || logins != 0 {
		t.Fatalf("calls = %d, logins = %d", calls, logins)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestRefreshLeavesProcessBehind: a sign-in command that succeeds but leaves a
// process holding its output (a browser started through xdg-open) succeeds.
func TestRefreshLeavesProcessBehind(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	f, marker := signInFake(t, fakeaws.Rule{})
	var out syncBuffer
	c := refreshCLI(f, &out, func(c *CLI) {
		c.AuthRefresh = []string{"sh", "-c", `sleep 5 >&2 & touch "$1"`, "sh", marker}
	})
	checked(t, c)
	start := time.Now()
	if _, err := c.Call(context.Background(), &Request{Service: "sts", Operation: "GetCallerIdentity"}); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}
