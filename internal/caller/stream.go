package caller

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/statiolake/aws-mcp/internal/awsname"
)

// Streamed responses
//
// The CLI writes the response of some operations (s3 GetObject, lambda Invoke)
// to a file named on its command line. For these it accepts no
// --cli-input-json and prints no input skeleton: every parameter is an option
// of its own. Which operations these are, and what their parameters are called
// and hold, is read from the service model of the installed CLI, whose place
// the CLI tells in its debug log.
//
// An option's value is not always taken literally. The CLI replaces a value
// that begins with file:// or fileb:// by the content of that file, reads the
// file that a streamed input parameter names, and parses what is not JSON for a
// structure, list or map as a shorthand in which "key@=file://x" is a file
// again. Nothing turns this off. An option may also be given by its beginning:
// --prof=x is --profile=x. So
//
//   - an option's name comes from the model, and a parameter whose option the
//     CLI would take for one of its own (--profile, --endpoint-url, ...) is
//     refused,
//   - a value has the JSON type of its parameter: only a JSON object or array
//     gets where the CLI knows shorthand, and
//   - text the CLI would take for a file or a URL is written to a file of ours,
//     and the CLI is given that file. It does not look at the content again.

// stream describes an operation whose response is streamed.
type stream struct {
	body     string // the output member that the CLI writes to the file
	params   map[string]param
	required []string
}

// param is one input member of a streamed operation.
type param struct {
	flag string // "--version-id"
	kind string // the model's type, or kindJSON, or kindUpload
	// taken is the CLI's own option that flag would be taken for, if any.
	taken string
}

const (
	kindJSON   = "json"   // any JSON value (a document, a JSON header)
	kindUpload = "upload" // a blob whose option names a file with the content
)

// serviceModel is the part of botocore's service-2.json used here.
type serviceModel struct {
	Operations map[string]struct {
		Input, Output *shapeRef
	} `json:"operations"`
	Shapes map[string]*shape `json:"shapes"`
}

type traits struct {
	Streaming        bool   `json:"streaming"`
	Document         bool   `json:"document"`
	JSONValue        bool   `json:"jsonvalue"`
	IdempotencyToken bool   `json:"idempotencyToken"`
	Location         string `json:"location"`
}

type shapeRef struct {
	Shape string `json:"shape"`
	traits
}

type shape struct {
	Type     string              `json:"type"`
	Members  map[string]shapeRef `json:"members"`
	Required []string            `json:"required"`
	Payload  string              `json:"payload"`
	Member   *shapeRef           `json:"member"`
	Value    *shapeRef           `json:"value"`
	Enum     []string            `json:"enum"`
	traits
}

var loadedRE = regexp.MustCompile(`(?m)Loading JSON file: (.+?)\r?$`)

// describeStream asks the CLI again about an operation it gave no skeleton for,
// this time for its log, and fills in op when the response is streamed. isAPI
// is false for what is no API operation; an error says why one cannot be run.
func (c *CLI) describeStream(ctx context.Context, op *operation) (isAPI bool, err error) {
	_, log, err := c.run(ctx, []string{op.service, op.name, "--generate-cli-skeleton", "input", "--debug"}, nil)
	if le, ok := err.(localError); ok {
		return false, le
	}
	// The CLI logs this for a command it builds from a service model, not for
	// its own commands, also when one has the name of an API operation.
	if !strings.Contains(log, "Event building-argument-table."+op.service+"."+op.name+": ") {
		return false, nil
	}
	var models, extras, globals []string
	for _, m := range loadedRE.FindAllStringSubmatch(log, -1) {
		switch filepath.Base(m[1]) {
		case "service-2.json", "service-2.json.gz":
			models = append(models, m[1])
		case "service-2.sdk-extras.json", "service-2.sdk-extras.json.gz":
			extras = append(extras, m[1])
		case "cli.json":
			globals = append(globals, m[1])
		}
	}
	if len(models) != 1 || len(globals) != 1 {
		return true, fmt.Errorf("its parameters are unknown: the CLI's debug log names %d service models and %d lists of global options instead of one each. Updating the AWS CLI may help", len(models), len(globals))
	}
	model, err := readModel(models[0], extras)
	var cli struct {
		Options map[string]json.RawMessage `json:"options"`
	}
	if err := errors.Join(err, readJSON(globals[0], &cli)); err != nil {
		return true, fmt.Errorf("its parameters are unknown: %w", err)
	}
	if len(cli.Options) == 0 {
		return true, fmt.Errorf("its parameters are unknown: %s lists no global options", globals[0])
	}
	return true, model.describe(op, cli.Options)
}

// readModel reads a service model with the corrections that the CLI merges into
// it.
func readModel(path string, extras []string) (*serviceModel, error) {
	var model map[string]any
	if err := readJSON(path, &model); err != nil {
		return nil, err
	}
	for _, x := range extras {
		var extra struct {
			Merge map[string]any `json:"merge"`
		}
		if err := readJSON(x, &extra); err != nil {
			return nil, err
		}
		merge(model, extra.Merge)
	}
	b, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	m := new(serviceModel)
	return m, json.Unmarshal(b, m)
}

// merge puts what extra has into base: objects are merged, all else replaced.
func merge(base, extra map[string]any) {
	for k, v := range extra {
		into, isObject := base[k].(map[string]any)
		from, areObjects := v.(map[string]any)
		if isObject && areObjects {
			merge(into, from)
		} else {
			base[k] = v
		}
	}
}

func readJSON(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		if r, err = gzip.NewReader(f); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if err := json.NewDecoder(r).Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// describe sets op.stream and op.skeleton from the model.
func (m *serviceModel) describe(op *operation, globals map[string]json.RawMessage) error {
	for name, def := range m.Operations {
		if awsname.CLIOperation(name) != op.name {
			continue
		}
		body := ""
		if def.Output != nil {
			body = m.shape(*def.Output).Payload
		}
		if body == "" || m.shape(m.shape(*def.Output).Members[body]).Type != "blob" {
			return errors.New("the CLI takes no JSON for it, and its response is not one stream of bytes (it is an event stream, or the CLI makes a file out of it)")
		}
		s := &stream{body: body, params: map[string]param{}}
		in := &shape{Type: "structure"}
		if def.Input != nil {
			in = m.shape(*def.Input)
		}
		for name, ref := range in.Members {
			p := param{flag: "--" + awsname.CLIOperation(name), kind: m.kind(ref)}
			for g := range globals {
				if g = "--" + g; strings.HasPrefix(g, p.flag) || p.kind == "boolean" && strings.HasPrefix(g, p.no()) {
					p.taken = g
				}
			}
			s.params[name] = p
			if slices.Contains(in.Required, name) && !ref.IdempotencyToken {
				s.required = append(s.required, name)
			}
		}
		slices.Sort(s.required)
		op.stream = s
		var err error
		op.skeleton, err = json.Marshal(m.placeholder(in, nil))
		return err
	}
	return errors.New("the CLI's model of the service does not have it")
}

// shape returns the shape that ref stands for, with the traits of both. An
// unknown one has no type.
func (m *serviceModel) shape(ref shapeRef) *shape {
	s, ok := m.Shapes[ref.Shape]
	if !ok {
		return &shape{}
	}
	merged := *s
	merged.Streaming = s.Streaming || ref.Streaming
	merged.Document = s.Document || ref.Document
	merged.JSONValue = s.JSONValue || ref.JSONValue
	if ref.Location != "" {
		merged.Location = ref.Location
	}
	return &merged
}

func (m *serviceModel) kind(ref shapeRef) string {
	s := m.shape(ref)
	switch {
	case s.Document, s.Type == "string" && s.JSONValue && s.Location == "header":
		return kindJSON
	case s.Type == "blob" && s.Streaming:
		return kindUpload
	}
	return s.Type
}

// placeholder returns the value the CLI's own input skeletons show for a shape.
func (m *serviceModel) placeholder(s *shape, within []string) any {
	of := func(ref *shapeRef) any {
		if ref == nil {
			return nil
		}
		if slices.Contains(within, ref.Shape) {
			return map[string]any{} // a shape that contains itself
		}
		return m.placeholder(m.shape(*ref), append(within[:len(within):len(within)], ref.Shape))
	}
	switch s.Type {
	case "structure":
		out := map[string]any{}
		for name, ref := range s.Members {
			out[name] = of(&ref)
		}
		return out
	case "list":
		return []any{of(s.Member)}
	case "map":
		return map[string]any{"KeyName": of(s.Value)}
	case "boolean":
		return true
	case "integer", "long":
		return 0
	case "float", "double":
		return 0.0
	case "timestamp":
		return "1970-01-01T00:00:00"
	case "string":
		if len(s.Enum) > 0 {
			return s.Enum[0]
		}
		return ""
	}
	return nil // a blob
}

// options returns params as the CLI's options, one argument each. Values that
// cannot be an argument are put in files of dir.
func (s *stream) options(params map[string]json.RawMessage, dir *callDir) ([]string, error) {
	for _, name := range s.required {
		if _, ok := params[name]; !ok {
			return nil, fmt.Errorf("missing required parameter %s", name)
		}
	}
	var args []string
	room := inlineParamLimit
	for _, name := range slices.Sorted(maps.Keys(params)) {
		p, ok := s.params[name]
		if !ok {
			return nil, fmt.Errorf("unknown parameter %q; the operation takes: %s", name, strings.Join(slices.Sorted(maps.Keys(s.params)), ", "))
		}
		if p.taken != "" {
			return nil, fmt.Errorf("the parameter %s cannot be sent: the AWS CLI takes the parameters of this operation only as options, and would take %s for its own %s", name, p.flag, p.taken)
		}
		arg, err := p.option(params[name], dir, &room)
		if err != nil {
			return nil, fmt.Errorf("the parameter %s %w", name, err)
		}
		args = append(args, arg)
	}
	return args, nil
}

// no is the option that sets a boolean parameter to false.
func (p param) no() string { return "--no-" + strings.TrimPrefix(p.flag, "--") }

var (
	integerRE = regexp.MustCompile(`^-?[0-9]+$`)
	// schemeRE is wider than the CLI's file:// and fileb://, so that a scheme
	// it learns later is no surprise.
	schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
)

// option returns the argument that sets p to the JSON value v. room is what is
// left of the bytes a command line may hold.
func (p param) option(v json.RawMessage, dir *callDir, room *int) (string, error) {
	var text string
	isText := v[0] == '"'
	if isText {
		if err := json.Unmarshal(v, &text); err != nil {
			return "", err
		}
	} else {
		text = string(v)
	}
	isNumber := v[0] == '-' || v[0] >= '0' && v[0] <= '9'

	switch p.kind {
	case "boolean":
		switch text := string(v); text {
		case "true":
			return p.flag, nil
		case "false":
			return p.no(), nil
		}
		return "", errors.New("must be true or false")
	case "integer", "long":
		if !integerRE.Match(v) {
			return "", errors.New("must be a whole number, written without a point or an exponent")
		}
	case "float", "double":
		if !isNumber {
			return "", errors.New("must be a number")
		}
	case "timestamp":
		if !isText && !isNumber {
			return "", errors.New("must be a time, such as \"2024-01-01T00:00:00Z\"")
		}
	case "structure", "map":
		if v[0] != '{' {
			return "", errors.New("must be an object")
		}
	case "list":
		if v[0] != '[' {
			return "", errors.New("must be a list")
		}
	case kindJSON:
		text = string(v)
	case "string":
		if !isText {
			return "", errors.New("must be a string")
		}
	case "blob", kindUpload:
		if !isText {
			return "", errors.New("must be a string with the content; for a JSON document, the text of the document")
		}
		path, err := dir.file([]byte(text))
		if err == nil && p.kind == "blob" {
			path = "fileb://" + path
		}
		return p.flag + "=" + path, err
	default:
		return "", fmt.Errorf("has a type this server does not know (%q)", p.kind)
	}

	literal := !schemeRE.MatchString(text) && !strings.Contains(text, "\x00")
	if literal && len(text) <= *room {
		*room -= len(text)
		return p.flag + "=" + text, nil
	}
	if strings.Contains(text, "\r") {
		return "", errors.New("cannot be given to the AWS CLI unchanged: a text with a carriage return may not also begin like a URL (file://, ...), hold a NUL or be very long. Send it without the carriage return")
	}
	path, err := dir.file([]byte(text))
	return p.flag + "=file://" + path, err
}

// callDir is a private directory for the files of one call, made with the first
// file.
type callDir struct {
	path  string
	files int
}

// file writes content to a new file and returns its name.
func (d *callDir) file(content []byte) (string, error) {
	if d.path == "" {
		dir, err := os.MkdirTemp("", "aws-mcp-")
		if err != nil {
			return "", err
		}
		d.path = dir
	}
	d.files++
	name := filepath.Join(d.path, fmt.Sprint(d.files))
	return name, os.WriteFile(name, content, 0o600)
}

func (d *callDir) remove() {
	if d.path != "" {
		os.RemoveAll(d.path)
	}
}

// runStream runs the CLI with args, which make it write a response's body to
// file, and stops it when the body is longer than MaxBodyBytes. tooLong tells
// that it was.
func (c *CLI) runStream(ctx context.Context, args []string, file string) (stdout *limitedBuffer, stderr string, tooLong bool, err error) {
	over := func() bool {
		fi, err := os.Stat(file)
		return err == nil && fi.Size() > c.MaxBodyBytes
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if over() {
					stop()
				}
			}
		}
	}()
	stdout, stderr, err = c.run(ctx, args, nil)
	return stdout, stderr, over(), err
}

// attachBody puts the body in file into member of the JSON result: as it is
// when it is UTF-8 text, else as base64 with "<member>Encoding": "base64".
func attachBody(result []byte, file, member string) (json.RawMessage, error) {
	m := map[string]any{}
	dec := json.NewDecoder(strings.NewReader(string(result)))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	body, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if utf8.Valid(body) {
		m[member] = string(body)
	} else {
		m[member] = base64.StdEncoding.EncodeToString(body)
		m[member+"Encoding"] = "base64"
	}
	return json.Marshal(m)
}
