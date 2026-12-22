# aws-mcp

Small MCP servers that let LLM agents work with AWS:

- **`aws-mcp`** calls **any AWS API** — one call at a time, or from a
  sandboxed, Python-like script with a boto3-style client.
- **`aws-rds-mcp`** runs read-only SQL on Aurora / RDS through the RDS Data
  API. It is a separate binary so you can give an agent database access
  independently of general AWS API access (or not at all).

It is a lightweight alternative to the Python AWS API MCP server from awslabs,
which uses around 700 MB per process; for documentation, pair it with AWS's
hosted AWS Knowledge MCP Server (see Tools). `aws-mcp` is a single static Go
binary that idles at about **9.5 MB RSS**
(`aws-rds-mcp`: about 9.1 MB).

```python
ec2 = aws.client("ec2", region="ap-northeast-1")
r = ec2.describe_instances(Filters=[{"Name": "instance-state-name", "Values": ["running"]}])
[(i["InstanceId"], i["InstanceType"]) for res in r["Reservations"] for i in res["Instances"]]
```

## Why

Agents mostly want to *run a small program* against AWS: list things across
regions, join two APIs, filter, count, and hand back only the answer. Doing
that through one-call-per-tool-invocation wastes context and turns; running
the agent's code in a full Python interpreter is heavy and not hermetic.

`aws-mcp` gives the agent [Starlark](https://github.com/google/starlark-go) —
Python syntax, deterministic, no file or network access — plus an `aws`
module that mirrors boto3 closely enough that code LLMs already know works.

Calls go through the **AWS CLI v2** (`aws <service> <operation>
--cli-input-json ...`). The operations of every service are reachable (the few
exceptions are under [Limitations](#limitations)), and credentials (profiles,
SSO, environment, IMDS, ...) are resolved by the CLI exactly as on your
terminal.

## Footprint

Measured on Linux x86-64 (`VmRSS` in `/proc/<pid>/status`, three runs each),
Go 1.25, `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"`, after
`initialize` and `tools/list`:

| | aws-mcp | aws-rds-mcp | awslabs AWS API MCP server |
|---|---|---|---|
| Idle RSS | **9.5 MB** (9712–9776 kB) | **9.1 MB** (9016–9368 kB) | ~700 MB |
| After a 100 000-element script | 16.8 MB | – | – |
| Distribution | one 8.4 MB static binary | one 7.9 MB static binary | Python package + dependencies |

Without `-ldflags="-s -w"` (as `go install` builds them) the binaries are
13.8 MB and 11.4 MB; idle RSS is within a few hundred kB of the stripped build.

Each AWS call additionally starts a short-lived `aws` CLI process while it
runs (the CLI is itself a bundled Python program); it exits when the call
returns, so it does not add to the idle footprint. Calls run concurrently
up to `--concurrency` (default 8).

## Install

Requirements: the [AWS CLI v2](https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html)
on `PATH` (or pass `--aws-cli PATH`) and Go 1.25+ to build (an older `go`
fetches the right toolchain automatically).

```sh
CGO_ENABLED=0 go install github.com/statiolake/aws-mcp/cmd/aws-mcp@latest
CGO_ENABLED=0 go install github.com/statiolake/aws-mcp/cmd/aws-rds-mcp@latest   # optional
```

`CGO_ENABLED=0` produces a fully static binary; without it the binary links
libc dynamically on Linux, which also works.

## Client configuration

### Claude Code

```sh
claude mcp add aws -- aws-mcp --region ap-northeast-1
# with a profile, shared with the project via .mcp.json:
claude mcp add --scope project aws -e AWS_PROFILE=dev -- aws-mcp --region ap-northeast-1
# the RDS Data API server, ideally with a profile that may only use rds-data
# and read the database user's secret:
claude mcp add aws-rds -e AWS_PROFILE=db-readonly -- aws-rds-mcp --region ap-northeast-1
```

or write `.mcp.json` yourself:

```json
{
  "mcpServers": {
    "aws": {
      "type": "stdio",
      "command": "aws-mcp",
      "args": ["--region", "ap-northeast-1"],
      "env": { "AWS_PROFILE": "dev" }
    },
    "aws-rds": {
      "type": "stdio",
      "command": "aws-rds-mcp",
      "args": ["--region", "ap-northeast-1"],
      "env": { "AWS_PROFILE": "db-readonly" }
    }
  }
}
```

### Codex

`~/.codex/config.toml`:

```toml
[mcp_servers.aws]
command = "aws-mcp"
args = ["--region", "ap-northeast-1"]
env = { AWS_PROFILE = "dev" }

[mcp_servers.aws-rds]
command = "aws-rds-mcp"
args = ["--region", "ap-northeast-1"]
env = { AWS_PROFILE = "db-readonly" }
```

## Tools of `aws-mcp`

### `run_script(script, region?)`

Runs a Starlark script. The scripting API:

| | |
|---|---|
| `aws.client(service, region=None)` | a client; `service` is the boto3 name (`"ec2"`, `"s3"`, `"logs"`, ...) |
| `client.describe_instances(**params)` | any operation in snake_case; keyword arguments are the API's PascalCase parameters, as in boto3; returns the response as dicts/lists |
| `client.call("DescribeInstances", **params)` | the same with the operation name as a string (any spelling) |
| `client.paginate("list_objects_v2", **params)` | list of pages, following `NextToken` / `Marker` / `ContinuationToken` / `LastEvaluatedKey` / ...; `_max_pages=N`, and `_input_token=` / `_output_token=` for unusual APIs |
| `aws.batch([(client, "op", {params}), ...], return_errors=False)` | runs calls concurrently and returns their results in order; with `return_errors=True` failures become `{"Error": {"Code", "Message"}}` |
| `aws.try_call(fn, *args, **kwargs)` | `(result, None)` or `(None, {"Code", "Message", ...})` — Starlark has no `try`/`except` |
| `json`, `math`, `time`, `sum()` | Starlark's standard modules; no `load()`, files or network |

A failed call stops the script with the AWS error code and message
(`InvalidInstanceID.NotFound (ec2.DescribeInstances): ...`) and a backtrace.
The tool returns everything printed plus the value of the final expression
(dicts and lists as compact JSON).

Limits per script (all configurable): 10 000 000 execution steps, 2 minutes of
wall time, 100 000 bytes of output (the rest is cut with a notice), 100 AWS
calls (each page counts).

### `call_aws(service, operation, params?, region?)`

One call, JSON in and out:
`{"service": "ec2", "operation": "DescribeVpcs", "params": {"VpcIds": ["vpc-1"]}}`.
Returns a single page.

### `describe_aws_operation(service, operation, skeleton_only?, max_length?)`

Shows what an operation takes, straight from the installed AWS CLI, without
calling AWS or needing credentials:

- the request skeleton from `aws <service> <operation> --generate-cli-skeleton input`
  (every parameter with a placeholder value of its type, nested structures
  included; for an operation whose response is a stream the CLI prints none,
  and the same is built from the CLI's own service model), and
- the CLI's reference page, `aws <service> <operation> help`, trimmed to
  NAME, DESCRIPTION, OPTIONS, OUTPUT and EXAMPLES (synopsis and global
  options dropped; `max_length` characters, default 20 000).

The CLI renders help through a pager without checking for a terminal, so the
server sets `PAGER=cat`/`MANPAGER=cat` and strips groff's bold/underline
sequences; it also hides the CLI config file for this one command so a
profile's `cli_help_output = browser` cannot open a browser. On Linux/macOS
the CLI needs `groff` or `mandoc` to render help; without them the tool still
returns the skeleton and says why the help is missing.

### Documentation

`aws-mcp` does not search or read the AWS documentation itself. Use AWS's
official, hosted [AWS Knowledge MCP Server](https://awslabs.github.io/mcp/servers/aws-knowledge-mcp-server)
alongside it: it searches and reads docs.aws.amazon.com (and more) through a
public endpoint AWS operates for this, needs no AWS account, and runs
nothing locally.

```sh
claude mcp add --transport http aws-knowledge https://knowledge-mcp.global.api.aws
```

## No operation lists

Nothing in `aws-mcp` enumerates services or operations, so a service or API
released tomorrow works as soon as the installed AWS CLI knows it (update the
CLI to get it):

- names are converted generically: `aws.client("bedrock-agent").list_agents()`
  and `call_aws("bedrock-agent", "ListAgents")` both run
  `aws bedrock-agent list-agents` (snake_case / PascalCase → the CLI's
  kebab-case; only three boto3 names differ from the CLI's: `s3` → `s3api`,
  `config` → `configservice`, `codedeploy` → `deploy`);
- `describe_aws_operation` reads parameters from the CLI's own model, and
  whether a name is an API operation at all is asked of the CLI too;
- so is which operations answer with a stream, and what their parameters are
  (see [Streamed responses](#streamed-responses)).

A test (`TestUnknownServiceEndToEnd`) drives a made-up `quantum-ledger`
service through `run_script`, `call_aws` and `describe_aws_operation` down to
the fake CLI.

## Streamed responses

The CLI writes the response of some operations to a file: S3 `GetObject`, Lambda
`Invoke`, Bedrock `InvokeModel`, Polly `SynthesizeSpeech` and some sixty others.
They are called like any other, and what the CLI wrote is put into the response
under the name it has in boto3 (`Body`, `Payload`, `AudioStream`, ...):

- Text (valid UTF-8) is returned as it is. Anything else is returned as base64,
  with `"BodyEncoding": "base64"` beside `Body` (`<name>Encoding` in general).
- A response longer than `--max-body` (1 MiB) is an error and nothing of it is
  returned; the CLI is stopped, so a huge object is not downloaded first. The
  call has been made by then. S3 objects can be read in parts with `Range`.
- The file is in a temporary directory that only the server's user can open. It
  is removed when the call ends, also when it fails, is cancelled or the server
  is told to stop. A server that is killed outright leaves it behind, with the
  `aws` process still writing to it.

The CLI accepts no `--cli-input-json` for these operations, only one option for
each parameter, and it does not take the value of an option literally: a value
that begins with `file://` is replaced by the content of that file, for example.
No setting turns this off. The server gives the CLI such a value in a form that
it cannot misread, so that a caller cannot read files of the machine through it.
What follows from that:

- A parameter must have the type the API gives it: a structure is an object, never
  the CLI's `Key=value` shorthand, and a number is a number, not a string.
- Content (`Payload`, `Body`, `inputStream`, ...) is a string that is sent as it is.
  JSON is sent as its text, `json.encode({...})` in a script. Binary content
  cannot be sent.
- A text that contains a carriage return and also begins like a URL
  (`file://...`), contains a NUL or is longer than about 64 KB is refused, unless
  it is content.
- A parameter named like one of the CLI's own options, or like the beginning of
  one, is refused. No operation of AWS CLI 2.44 has one.
- These operations need a CLI whose debug log says where its service models and
  its own options are described. 2.9 is new enough; with one that is too old
  (2.0.30) they are refused, and the answer says so.

## The AWS profile is the boundary

A server runs with one AWS profile, and the person who starts it decides which:
`--profile`, or `AWS_PROFILE` in the server's environment. No tool of either
server and nothing in a script takes a profile; a call that sends one anyway is
refused and told so, not run on the server's profile instead. For two profiles,
start two servers and let the client's permissions decide which one the agent
may use, and when:

```sh
claude mcp add aws-dev -e AWS_PROFILE=dev -- aws-mcp
claude mcp add aws-prod-readonly -e AWS_PROFILE=prod-readonly -- aws-mcp
```

Nothing else a caller sends is a way around it:

- Service, operation and region must look like names, so none can be a CLI
  option such as `--profile=...` or `--endpoint-url=...`.
- Only API operations run. Before the first call of an operation the CLI is asked
  for its input skeleton, which only API operations have, or, when the response
  is a stream, whether it built the command from a service model; `configure`,
  `sso login`, `s3 cp` and the like are refused.
- A name defined in the CLI's alias file (`~/.aws/cli/alias`) is refused: an
  alias can run any command with any profile. If one of your aliases has the
  name of a real service or operation, rename it to use that operation here.
- Parameters are one JSON document in which the CLI takes every value
  literally: `file://...` is a string, not the file. Where the CLI takes no JSON
  they arrive just as literally, and none can become an option such as
  `--profile` (see [Streamed responses](#streamed-responses)).

What the boundary does not cover:

- Whoever can edit the MCP configuration can start another server with another
  profile, and an agent that can run commands or read `~/.aws` on the same
  machine does not need this server. Restrict that in the agent.
- What the profile itself may do. The response of `sts:AssumeRole` or
  `iam:CreateAccessKey`, or a secret that holds keys, contains usable
  credentials. No call through this server can use them, but a program
  elsewhere can: deny such actions in IAM.
- Credentials in the server's environment. The CLI prefers `AWS_ACCESS_KEY_ID`
  over `AWS_PROFILE`, but not over `--profile`.

## Permissions

`aws-mcp` does not restrict what the API operations that `run_script` and
`call_aws` run may do: any of them runs that the profile's credentials are
allowed to perform, writes and deletes included. Restrict agents with IAM. To
keep them read-only, run the server with a profile whose role has the
`ReadOnlyAccess` managed policy (or a narrower policy of your own):

```sh
claude mcp add aws -e AWS_PROFILE=readonly -- aws-mcp
```

Claude Code's per-tool permission prompts are a second layer on top: as long
as `run_script` and `call_aws` are not on the allow list, Claude Code asks
before each call and shows the script or request.

## Configuration of `aws-mcp`

Every flag has an environment variable default.

| Flag | Env | Default | |
|---|---|---|---|
| `--region` | `AWS_MCP_REGION` | CLI's own | default region |
| `--profile` | `AWS_MCP_PROFILE` | CLI's own | the profile of every call |
| `--aws-cli` | `AWS_MCP_AWS_CLI` | `aws` | path to the AWS CLI v2 |
| `--call-timeout` | `AWS_MCP_CALL_TIMEOUT` | `1m` | per AWS call |
| `--script-timeout` | `AWS_MCP_SCRIPT_TIMEOUT` | `2m` | per script |
| `--max-steps` | `AWS_MCP_MAX_STEPS` | 10000000 | Starlark steps per script |
| `--max-output` | `AWS_MCP_MAX_OUTPUT` | 100000 | bytes per tool result |
| `--max-calls` | `AWS_MCP_MAX_CALLS` | 100 | AWS calls per script |
| `--concurrency` | `AWS_MCP_CONCURRENCY` | 8 | parallel CLI processes |
| `--max-pages` | `AWS_MCP_MAX_PAGES` | 20 | default `paginate` page limit |
| `--max-body` | `AWS_MCP_MAX_BODY` | 1048576 | longest streamed response accepted, in bytes (S3 `GetObject`, Lambda `Invoke`, ...) |
| `--auth-refresh` | `AWS_MCP_AUTH_REFRESH` | none | command that signs in again when credentials expire, as a JSON array (below) |
| `--auth-refresh-timeout` | `AWS_MCP_AUTH_REFRESH_TIMEOUT` | `5m` | per run of that command |

The region resolves as: `aws.client` argument > tool argument > `--region` >
`AWS_MCP_REGION` > the CLI's own resolution (`AWS_REGION`, config files).

The profile is the server's and resolves as: `--profile` > `AWS_MCP_PROFILE` >
the CLI's own resolution (`AWS_PROFILE`, else the default credentials). No call
can change it (see "The AWS profile is the boundary").

### Signing in again when credentials expire

With an SSO (IAM Identity Center) profile or `aws login`, the sign-in expires
after some hours and every call fails until you sign in again. Give the server
the command that signs in, and it runs it for you when that happens, like
Claude Code's `awsAuthRefresh`:

```sh
claude mcp add aws -e AWS_PROFILE=my-sso-profile -- aws-mcp --auth-refresh '["aws","sso","login"]'
```

```json
{
  "mcpServers": {
    "aws": {
      "type": "stdio",
      "command": "aws-mcp",
      "args": ["--auth-refresh", "[\"aws\",\"sso\",\"login\"]"],
      "env": { "AWS_PROFILE": "my-sso-profile" }
    }
  }
}
```

The value is the command's argv as a JSON array (no shell), e.g.
`["aws","sso","login","--profile","my-sso-profile"]` or `["aws","login"]`.
There is no default: nothing opens a browser unless you configure it.

When a call fails because its credentials have expired, the server

1. runs the command once, with `AWS_PROFILE` set to `--profile` when the server
   was given one (otherwise the inherited environment decides), so
   `["aws","sso","login"]` signs in the server's profile. `aws sso login` opens
   the browser and waits for you; the command's output (including the sign-in
   URL and code) goes to the server's stderr, never to stdout, which carries
   MCP, and it gets no stdin;
2. retries the failed call **once**. Each call starts a new CLI process, which
   reads the new token from the CLI's cache, so nothing else needs reloading.

Calls that fail together (`aws.batch`, parallel tool calls) share one run of
the command, and calls that started before a run ended take its outcome
instead of starting another: one browser window, not one per call.
The command runs on its own clock (`--auth-refresh-timeout`), not the call's
or the script's: if a tool call gives up waiting, the sign-in carries on and
the error says to finish it and retry. If the command fails or times out, or
the call is still expired afterwards, the tool result says so, with the
command's output and the exact command to run yourself.

"Expired" means precisely the CLI's messages for an expired or missing
sign-in (`Error loading SSO Token`, `The SSO session associated with this
profile has expired`, `Token has expired and refresh failed`, the `aws login`
equivalents) and the service error codes `ExpiredToken` /
`ExpiredTokenException` (and `InvalidGrantException` from SSO's
`CreateToken`). `AccessDenied`, throttling, `RequestExpired` (also what a
skewed clock gets), `Unable to locate credentials` and unknown profiles never
trigger it. Without `--auth-refresh`, an expired call's error says how to sign
in and how to turn this on.

## `aws-rds-mcp`: `rds_query(resource_arn, secret_arn, database, sql, parameters?, region?)`

Read-only SQL on Aurora / RDS through the
[RDS Data API](https://docs.aws.amazon.com/AmazonRDS/latest/AuroraUserGuide/data-api.html),
authenticating with the Secrets Manager secret you pass — intended for a
read-only database user's secret. Two protections:

1. Only a single read statement (`SELECT`, `WITH`, `SHOW`, `EXPLAIN`,
   `DESCRIBE`) without write keywords is accepted; the check skips literals and
   comments and is applied with both standard and backslash string escaping.
2. The statement runs inside a Data API transaction (made `READ ONLY` where
   the engine supports it, i.e. PostgreSQL) that is **always rolled back**.

`parameters` fills `:name` placeholders: `{"id": 42}`. The result is
`{"columns", "records", "numberOfRecords", "rolledBack"}`.

Flags (environment defaults use the `AWS_RDS_MCP_` prefix): `--region`,
`--profile` (the profile of every query, see "The AWS profile is the
boundary"), `--aws-cli`, `--call-timeout` (default `1m`), `--max-output`
(default 100000 bytes), and `--auth-refresh` / `--auth-refresh-timeout` as for
`aws-mcp` (see "Signing in again when credentials expire").

## Examples

Count running instances per region, all regions at once:

```python
regions = [r["RegionName"] for r in aws.client("ec2").describe_regions()["Regions"]]
rs = aws.batch([(aws.client("ec2", region=r), "describe_instances",
                 {"Filters": [{"Name": "instance-state-name", "Values": ["running"]}]})
                for r in regions], return_errors=True)
{r: sum([len(x["Instances"]) for x in res.get("Reservations", [])]) for r, res in zip(regions, rs)}
```

IAM users without MFA:

```python
iam = aws.client("iam")
users = [u for p in iam.paginate("list_users") for u in p["Users"]]
mfa = aws.batch([(iam, "list_mfa_devices", {"UserName": u["UserName"]}) for u in users])
[u["UserName"] for u, m in zip(users, mfa) if not m["MFADevices"]]
```

Read a small object from S3:

```python
aws.client("s3").get_object(Bucket="my-bucket", Key="config.json")["Body"]
```

## Limitations

- Each call costs one CLI start-up (~0.3–1 s); use `aws.batch` to overlap them.
  The first call of an operation in the life of a server costs one more, for
  the check that it is an API operation, and two more when its response is a
  stream.
- `paginate` recognises continuation tokens by name (botocore's paginator
  models are not visible through the CLI); pass `_input_token`/`_output_token`
  for APIs it does not know.
- Operations that answer with an event stream are not supported: S3
  `SelectObjectContent`, and those the CLI itself leaves out (Bedrock
  `ConverseStream`, ...). Nor is `iam CreateVirtualMFADevice`, whose response the
  CLI turns into an image file.
- Binary input is not supported: a blob parameter takes a string, which is sent as
  it is (`--cli-binary-format raw-in-base64-out`).
- Requires AWS CLI **v2**.

## Development

```sh
go vet ./... && go test ./...
```

Tests never touch AWS: the test binary doubles as a fake `aws` executable
(`internal/fakeaws`) that answers from canned rules and logs each invocation. It
reads its command line as the real one does and refuses what that refuses, except
that it does not know the parameters of operations that take JSON.

Layout:

```
cmd/aws-mcp/        AWS API server: flags, tool definitions
cmd/aws-rds-mcp/    RDS Data API server (rds_query)
internal/mcpx/      helpers shared by both commands
internal/caller/    Caller interface + AWS CLI backend (+ what may reach the
                    CLI's command line, + sign-in refresh)
internal/script/    Starlark runtime and the aws module
internal/rdsdata/   rds_query: SQL guard + rolled-back Data API transaction
internal/awsname/   boto3 / API / CLI name conversion
internal/fakeaws/   fake aws executable for tests
```

## License

MIT. This is an independent, clean-room implementation; it contains no code
from awslabs/mcp.
