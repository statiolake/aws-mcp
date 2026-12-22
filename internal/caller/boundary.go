package caller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/singleflight"

	"github.com/statiolake/aws-mcp/internal/awsname"
)

// The boundary
//
// A server runs with the credentials of one AWS profile, chosen by the person
// who starts it. Nothing a caller sends may change that, so a Request has no
// profile, and the parts of it that reach the CLI's command line outside the
// parameters pass checkOperation and checkRegion first:
//
//   - a service or operation looks like a name (letters and digits with single
//     separators between them), so it cannot be an option such as --profile=x,
//   - neither is a name in the CLI's alias file: an alias may run any command,
//     with any profile, and may take the place of a real service or operation,
//   - the installed CLI describes the two as an API operation. What is not one
//     (configure, sso login, s3 cp, whatever a later CLI adds) is refused
//     without being listed anywhere, and
//   - a region looks like a region name.
//
// The parameters are one JSON document given to --cli-input-json. The CLI takes
// the values in it literally: "file://x" and "http://x" stay these strings. For
// an operation whose response is a stream they are options, which the CLI does
// not take literally; stream.go says how they stay what the caller sent.

// ProfileRefused is the whole answer to a caller that sends a profile. Such a
// call is meant for one account and must not run on another, so it is refused
// instead of the profile being ignored.
const ProfileRefused = "`profile` is not accepted, so this was refused instead of being run with the server's own AWS profile. " +
	"The profile is fixed by the person who starts this MCP server (AWS_PROFILE or --profile in the MCP configuration), and nothing sent to the server can choose another. " +
	"If the server's own profile is the one you want, send the same again without the profile. " +
	"If you need another profile, ask that person to add a second server that is started with it."

// NamesProfile reports whether an argument called name is an attempt to choose
// the profile ("profile", "aws_profile", "AWS_PROFILE", ...).
func NamesProfile(name string) bool { return strings.Contains(strings.ToLower(name), "profile") }

var (
	serviceRE   = regexp.MustCompile(`^[A-Za-z0-9]+(-[A-Za-z0-9]+)*$`)
	operationRE = regexp.MustCompile(`^[A-Za-z0-9]+([-_][A-Za-z0-9]+)*$`)
	regionRE    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
)

// operation is an API operation of the installed CLI, in the CLI's spelling.
// Only checkOperation makes one, and only an operation is put on a command line.
type operation struct {
	service, name string
	// skeleton is the input skeleton (compact JSON); "{}" when the operation
	// takes no parameters.
	skeleton json.RawMessage
	// stream is set for an operation whose response is a stream.
	stream *stream
}

// cannotRunError says why an API operation cannot be run.
type cannotRunError struct{ error }

// operations remembers which operations the CLI has described.
type operations struct {
	asking singleflight.Group
	known  sync.Map // "service name" -> *operation
}

// checkOperation returns the API operation that service and name stand for, or
// a refusal. The first use of an operation asks the CLI for its input skeleton,
// which costs one CLI start (two when the response is a stream) and calls
// nothing.
func (c *CLI) checkOperation(ctx context.Context, service, name string) (*operation, error) {
	refuse := func(code, format string, args ...any) error {
		return &APIError{Service: service, Operation: name, Code: code, Message: fmt.Sprintf(format, args...)}
	}
	if !serviceRE.MatchString(service) {
		return nil, refuse(CodeInvalidOperation, "invalid service name %q: it must be a boto3 client name, letters and digits with single hyphens between them, such as ec2 or rds-data. Nothing else, and no CLI option, can be given in its place.", service)
	}
	if !operationRE.MatchString(name) {
		return nil, refuse(CodeInvalidOperation, "invalid operation name %q: it must be an API operation in one of the spellings DescribeInstances, describe_instances or describe-instances. Nothing else, and no CLI option, can be given in its place.", name)
	}
	op := &operation{service: awsname.CLIService(service), name: awsname.CLIOperation(name)}
	aliases, err := cliAliases()
	if err != nil {
		return nil, refuse(CodeCLI, "cannot read the AWS CLI's alias file ~/.aws/cli/alias, so an alias in it could not be told from an API operation and nothing was run: %v. Ask the person who runs this server to make the file readable.", err)
	}
	for _, n := range []string{op.service, op.name} {
		if aliases[n] {
			return nil, refuse(CodeInvalidOperation, "%q is an alias in the AWS CLI's alias file (~/.aws/cli/alias). An alias can run any command with any profile, so this server runs none. "+
				"Call the API operation by its own service and operation name; if %q already is that name, ask the person who runs this server to rename the alias.", n, n)
		}
	}

	key := op.service + " " + op.name
	if known, ok := c.operations.known.Load(key); ok {
		return known.(*operation), nil
	}
	// Calls made together share one question, which goes on when the caller that
	// asked it first gives up.
	answer := c.operations.asking.DoChan(key, func() (any, error) {
		ctx := context.WithoutCancel(ctx)
		stdout, stderr, err := c.run(ctx, []string{op.service, op.name, "--generate-cli-skeleton", "input"}, nil)
		if le, ok := err.(localError); ok {
			return nil, le
		}
		var skeleton bytes.Buffer
		if err == nil && json.Compact(&skeleton, stdout.Bytes()) == nil && skeleton.Len() > 0 && skeleton.Bytes()[0] == '{' {
			op.skeleton = skeleton.Bytes()
			c.operations.known.Store(key, op)
			return op, nil
		}
		isAPI, err := c.describeStream(ctx, op)
		switch {
		case isAPI && err == nil:
			c.operations.known.Store(key, op)
			return op, nil
		case isAPI:
			return nil, cannotRunError{err}
		case err != nil:
			return nil, err
		}
		return nil, errors.New(firstLine(ParseCLIError(stderr).Message))
	})
	select {
	case r := <-answer:
		var le localError
		var cannot cannotRunError
		switch {
		case errors.As(r.Err, &le):
			return nil, refuse(le.code, "%s", le.msg)
		case errors.As(r.Err, &cannot):
			return nil, refuse(CodeInvalidOperation, "`aws %s` is an API operation that this server cannot run, and nothing was run: %v.", key, cannot.error)
		case r.Err != nil:
			return nil, refuse(CodeInvalidOperation, "`aws %s` is not an API operation of the installed AWS CLI, and nothing was run. The server runs only API operations, no other command of the CLI (configure, sso login, s3 cp, ...). "+
				"Check the service name (as in boto3) and the operation name (as in the API reference); an operation newer than the installed CLI needs a newer one, and the CLI has none that answer with an event stream. The CLI said: %s", key, r.Err)
		}
		return r.Val.(*operation), nil
	case <-ctx.Done():
		return nil, refuse(CodeTimeout, "timed out while the AWS CLI was asked whether `aws %s` is an API operation: %v", key, ctx.Err())
	}
}

// checkParams refuses parameters for an operation that takes none: the CLI
// drops them without a word for some of these operations.
func (op *operation) checkParams(params map[string]json.RawMessage) error {
	if string(op.skeleton) != "{}" || len(params) == 0 {
		return nil
	}
	names := make([]string, 0, len(params))
	for n := range params {
		names = append(names, n)
	}
	sort.Strings(names)
	return fmt.Errorf("the operation takes no parameters, but was given %s; nothing was run. Send it without parameters", strings.Join(names, ", "))
}

// checkRegion refuses a region that could be anything but a region name.
func checkRegion(region string) error {
	if region != "" && !regionRE.MatchString(region) {
		return fmt.Errorf("invalid region %q: it must be a region name, lower-case letters and digits with single hyphens between them, such as ap-northeast-1. No CLI option can be given in its place; nothing was run", region)
	}
	return nil
}

// cliAliases returns the names defined anywhere in the CLI's alias file, an INI
// file at a place the CLI does not let anyone change. The sections are ignored:
// a name that is an alias of one command is refused for all of them.
func cliAliases() (map[string]bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		// Without $HOME the CLI looks the user up.
		u, uerr := user.Current()
		if uerr != nil {
			return nil, err
		}
		home = u.HomeDir
	}
	b, err := os.ReadFile(filepath.Join(home, ".aws", "cli", "alias"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	lines := bufio.NewScanner(bytes.NewReader(b))
	lines.Buffer(nil, len(b)+1)
	for lines.Scan() {
		// Keys are case-insensitive and end at the first "=" or ":".
		if i := strings.IndexAny(lines.Text(), "=:"); i >= 0 {
			names[strings.ToLower(strings.TrimSpace(lines.Text()[:i]))] = true
		}
	}
	return names, lines.Err()
}
