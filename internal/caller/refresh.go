package caller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Signing in again when credentials expire
//
// Every call is a fresh CLI process that reads the SSO token cache (or the
// `aws login` session) itself, so there is no credential cache in this server
// to invalidate: once the person has signed in again, running the call again
// is all it takes.
//
// When a call fails with an expired-credentials error (IsExpiredCredentials)
// and CLI.AuthRefresh is set, Call runs that command once and retries the call
// once. The command runs
//
//   - with AWS_PROFILE set to the server's profile when it was given one
//     (CLI.Profile; so ["aws", "sso", "login"] signs in the right profile),
//   - with no stdin and its output on AuthRefreshOutput (stderr), never on the
//     server's stdout, which carries the MCP protocol,
//   - detached from the call's own deadline and bounded by
//     AuthRefreshTimeout, because a browser sign-in takes longer than an AWS
//     call or a script may.
//
// Calls that fail together (aws.batch, concurrent tool calls) share one run: a
// call that fails while a run is going waits for it, and a call that started
// before a run finished takes that run's outcome instead of starting another (a
// cancelled sign-in does not open the browser again for every straggler).

// IsExpiredCredentials reports whether err means the call's credentials have
// expired or the sign-in they come from is missing, i.e. signing in again
// (aws sso login, aws login) fixes it. Permission errors (AccessDenied),
// throttling, unknown profiles and the absence of any configured credentials
// ("Unable to locate credentials") are not expiry.
func IsExpiredCredentials(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Code {
	case "ExpiredToken", "ExpiredTokenException":
		// Temporary credentials the service rejects as expired.
		return true
	case "InvalidGrantException":
		// The SSO OIDC refresh token was rejected while refreshing the
		// access token.
		return ae.Operation == "CreateToken"
	case CodeNoCredentials, CodeCLI:
		for _, s := range expiredMessages {
			if strings.Contains(ae.Message, s) {
				return true
			}
		}
	}
	return false
}

// expiredMessages are the CLI's (botocore's) client-side messages for an
// expired or missing sign-in.
var expiredMessages = []string{
	// SSOTokenLoadError: no cached token for the SSO session, or an unreadable one.
	"Error loading SSO Token:",
	// UnauthorizedSSOTokenError: the portal rejected the cached token.
	"The SSO session associated with this profile has expired or is otherwise invalid",
	// TokenRetrievalError from the SSO token provider.
	"Token has expired and refresh failed",
	// LoginRefreshRequired / LoginTokenLoadError: `aws login` sessions.
	"Your session has expired or credentials have changed",
	"Error loading login session token:",
}

// refresher is the state of the AuthRefresh runs.
type refresher struct {
	mu      sync.Mutex
	gen     int         // number of completed runs
	running *refreshRun // the run in progress, if any
	last    *refreshRun // the last completed run
}

type refreshRun struct {
	done    chan struct{}
	err     error // set before done is closed
	started time.Time
	out     *tailBuffer
}

// Call implements Caller.
func (c *CLI) Call(ctx context.Context, req *Request) (json.RawMessage, error) {
	gen := c.refresh.generation()
	out, err := c.callOnce(ctx, req)
	if !IsExpiredCredentials(err) {
		return out, err
	}
	if len(c.AuthRefresh) == 0 {
		return nil, appendMessage(err, "Sign in again (for an SSO profile: "+c.loginHint()+") and retry. "+
			"To have the server do this itself when credentials expire, start it with --auth-refresh '[\"aws\",\"sso\",\"login\"]'.")
	}
	if rerr := c.awaitRefresh(ctx, gen); rerr != nil {
		return nil, appendMessage(err, rerr.Error())
	}
	out, err = c.callOnce(ctx, req)
	if IsExpiredCredentials(err) {
		return nil, appendMessage(err, fmt.Sprintf("The credentials were still expired after %s succeeded. "+
			"Check that this command signs in the profile the server uses, or sign in yourself (%s) and retry.",
			c.refreshCommandText(), c.loginHint()))
	}
	return out, err
}

func (r *refresher) generation() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gen
}

// awaitRefresh joins the running refresh, reuses the outcome of one that
// completed after the call started (gen), or starts one, and waits for it or
// for ctx.
func (c *CLI) awaitRefresh(ctx context.Context, gen int) error {
	r := c.refresh
	r.mu.Lock()
	run := r.running
	switch {
	case run != nil:
	case r.gen != gen:
		run = r.last
	default:
		run = &refreshRun{done: make(chan struct{}), started: time.Now(), out: &tailBuffer{max: 4 << 10}}
		r.running = run
		go func() {
			run.err = c.runRefresh(run.out)
			r.mu.Lock()
			r.running, r.last = nil, run
			r.gen++
			r.mu.Unlock()
			close(run.done)
		}()
	}
	r.mu.Unlock()

	select {
	case <-run.done:
		return run.err
	case <-ctx.Done():
		msg := fmt.Sprintf("The credentials expired, so the server started %s %s ago to sign in again; "+
			"it is still running (waiting for the sign-in in the browser, at most %s in all), and this call could not wait longer (%v). "+
			"Finish signing in, then retry the call.",
			c.refreshCommandText(), time.Since(run.started).Round(time.Second), c.AuthRefreshTimeout, ctx.Err())
		if o := strings.TrimSpace(run.out.String()); o != "" {
			msg += "\nIts output so far:\n" + o
		}
		return errors.New(msg)
	}
}

// runRefresh runs AuthRefresh once and describes a failure completely.
func (c *CLI) runRefresh(tail *tailBuffer) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.AuthRefreshTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.AuthRefresh[0], c.AuthRefresh[1:]...)
	cmd.Env = append(os.Environ(), c.Env...)
	if c.Profile != "" {
		cmd.Env = withEnv(cmd.Env, []string{"AWS_PROFILE=" + c.Profile})
	}
	// cmd.Stdin stays nil (/dev/null): the server's stdin is the MCP channel.
	w := io.MultiWriter(c.AuthRefreshOutput, tail)
	cmd.Stdout, cmd.Stderr = w, w
	cmd.WaitDelay = 2 * time.Second
	fmt.Fprintf(c.AuthRefreshOutput, "aws-mcp: credentials expired; running %s\n", c.refreshCommandText())
	err := cmd.Run()
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		// ErrWaitDelay: the command succeeded, but something it started
		// (a browser opened through xdg-open, say) still holds its output.
		return nil
	}
	var why string
	switch {
	case ctx.Err() != nil:
		why = fmt.Sprintf("did not finish within %s (the --auth-refresh-timeout)", c.AuthRefreshTimeout)
	default:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			why = "failed (" + err.Error() + ")"
		} else {
			why = "could not be started (" + err.Error() + ")"
		}
	}
	msg := fmt.Sprintf("The credentials expired and the sign-in command %s %s. "+
		"Run it yourself in a terminal (%s), then retry the call.",
		c.refreshCommandText(), why, shellCommand(c.AuthRefresh, c.Profile))
	if o := strings.TrimSpace(tail.String()); o != "" {
		msg += "\nIts output:\n" + o
	}
	return errors.New(msg)
}

// refreshCommandText is the command and the profile it is given, for messages.
func (c *CLI) refreshCommandText() string {
	s := "`" + strings.Join(c.AuthRefresh, " ") + "`"
	if c.Profile != "" {
		s += " (with AWS_PROFILE=" + c.Profile + ")"
	}
	return s
}

// shellCommand renders argv for a person to type, with the profile the
// command was given.
func shellCommand(argv []string, profile string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n'\"\\$`;&|<>()*?[]{}!#~") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		q[i] = a
	}
	s := strings.Join(q, " ")
	if profile != "" {
		s = "AWS_PROFILE=" + profile + " " + s
	}
	return s
}

func (c *CLI) loginHint() string {
	if c.Profile == "" {
		return "aws sso login"
	}
	return "aws sso login --profile " + c.Profile
}

// appendMessage adds a paragraph to an APIError's message.
func appendMessage(err error, s string) error {
	var ae *APIError
	if !errors.As(err, &ae) {
		return fmt.Errorf("%w\n%s", err, s)
	}
	e := *ae
	e.Message = strings.TrimRight(e.Message, "\n") + "\n" + s
	return &e
}

// tailBuffer keeps the last max bytes written to it; safe for concurrent use.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
