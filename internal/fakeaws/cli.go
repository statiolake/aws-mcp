package fakeaws

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/statiolake/aws-mcp/internal/awsname"
)

// This file reads a command line the way the AWS CLI v2 does, including what is
// dangerous about it: options may be shortened, and an option's value may name
// a file. A caller that relies on what the real CLI refuses fails here too.
//
// It is kinder than the real CLI in one way: it has no models of operations that
// take JSON, so it does not check the names and types in --cli-input-json.

// globals are the CLI's options for every command; true for those with a value.
var globals = map[string]bool{
	"--ca-bundle": true, "--cli-binary-format": true, "--cli-connect-timeout": true, "--cli-error-format": true,
	"--cli-read-timeout": true, "--color": true, "--endpoint-url": true, "--output": true, "--profile": true,
	"--query": true, "--region": true,
	"--cli-auto-prompt": false, "--debug": false, "--help": false, "--no-cli-auto-prompt": false, "--no-cli-pager": false,
	"--no-paginate": false, "--no-sign-request": false, "--no-verify-ssl": false, "--version": false,
}

// usageError is a command line the CLI refuses (exit status 252).
type usageError struct{ error }

func usagef(format string, args ...any) error {
	return usageError{fmt.Errorf("An error occurred (ParamValidation): "+format, args...)}
}

func unknownOptions(args []string) error {
	return usageError{fmt.Errorf("Unknown options: %s", strings.Join(args, ", "))}
}

// takeOptions removes the options that known has from args and returns their
// values. Like argparse it accepts an option's beginning if only one fits.
func takeOptions(args []string, known map[string]bool) (values map[string]string, rest []string, err error) {
	values = map[string]string{}
	for i := 0; i < len(args); i++ {
		name, value, joined := strings.Cut(args[i], "=")
		if _, ok := known[name]; !ok && strings.HasPrefix(name, "--") {
			var fits []string
			for k := range known {
				if strings.HasPrefix(k, name) {
					fits = append(fits, k)
				}
			}
			if len(fits) > 1 {
				slices.Sort(fits)
				return nil, nil, usagef("ambiguous option: %s could match %s", args[i], strings.Join(fits, ", "))
			}
			if len(fits) == 1 {
				name = fits[0]
			}
		}
		takesValue, ok := known[name]
		switch {
		case !ok:
			rest = append(rest, args[i])
			continue
		case !takesValue && joined:
			return nil, nil, usagef("argument %s: ignored explicit argument '%s'", name, value)
		case takesValue && !joined:
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
				return nil, nil, usagef("argument %s: expected one argument", name)
			}
			i++
			value = args[i]
		}
		values[name] = value
	}
	return values, rest, nil
}

type model struct {
	Operations map[string]struct {
		Input, Output struct{ Shape string }
	}
	Shapes map[string]modelShape
}

type modelShape struct {
	Type      string
	Required  []string
	Payload   string
	Streaming bool
	JSONValue bool
	Shape     string // in a member: the shape it refers to
	Members   map[string]modelShape
	Token     bool `json:"idempotencyToken"`
}

// loadModel returns the fake's model of a CLI service and the files it is read
// from; a nil model when there is none.
func loadModel(service string) (*model, []string) {
	if service == "s3api" {
		service = "s3"
	}
	// The model comes first, then what is merged into it.
	files, _ := filepath.Glob(filepath.Join(os.Getenv("FAKE_AWS_MODELS"), service, "*", "service-2.*json"))
	slices.Sort(files)
	if len(files) == 0 {
		return nil, nil
	}
	var merged map[string]any
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			panic(err)
		}
		var v map[string]any
		if err := json.Unmarshal(b, &v); err != nil {
			panic(f + ": " + err.Error())
		}
		if i == 0 {
			merged = v
		} else {
			merge(merged, v["merge"].(map[string]any))
		}
	}
	b, _ := json.Marshal(merged)
	m := new(model)
	if err := json.Unmarshal(b, m); err != nil {
		panic(err)
	}
	return m, files
}

func merge(base, extra map[string]any) {
	for k, v := range extra {
		into, isObject := base[k].(map[string]any)
		if from, ok := v.(map[string]any); ok && isObject {
			merge(into, from)
		} else {
			base[k] = v
		}
	}
}

// writesFile reports whether the CLI writes the operation's response to a file,
// and returns the shape of its input.
func (m *model) writesFile(operation string) (input modelShape, ok bool) {
	if m == nil {
		return modelShape{}, false
	}
	for name, op := range m.Operations {
		if awsname.CLIOperation(name) == operation {
			// A blob, or an event stream.
			return m.Shapes[op.Input.Shape], m.Shapes[op.Output.Shape].Payload != ""
		}
	}
	return modelShape{}, false
}

// parseOptions reads the arguments of an operation that writes its response to
// a file.
func (m *model) parseOptions(in modelShape, args []string) (input map[string]any, outFile string, err error) {
	known := map[string]bool{}
	member := map[string]string{}
	for name, ref := range in.Members {
		flag := "--" + awsname.CLIOperation(name)
		isBool := m.Shapes[ref.Shape].Type == "boolean"
		known[flag], member[flag] = !isBool, name
		if isBool {
			no := "--no-" + flag[2:]
			known[no], member[no] = false, name
		}
	}
	values, rest, err := takeOptions(args, known)
	if err != nil {
		return nil, "", err
	}
	var missing []string
	for _, name := range in.Required {
		flag := "--" + awsname.CLIOperation(name)
		if _, ok := values[flag]; !ok && !in.Members[name].Token {
			missing = append(missing, flag)
		}
	}
	i := slices.IndexFunc(rest, func(a string) bool { return !strings.HasPrefix(a, "-") || strings.Contains(a, " ") })
	if i < 0 {
		missing = append(missing, "outfile")
	} else {
		outFile = rest[i]
		rest = slices.Delete(slices.Clone(rest), i, i+1)
	}
	if len(missing) > 0 {
		return nil, "", usagef("the following arguments are required: %s", strings.Join(missing, ", "))
	}
	if len(rest) > 0 {
		return nil, "", unknownOptions(rest)
	}
	input = map[string]any{}
	for _, flag := range slices.Sorted(maps.Keys(values)) {
		name := member[flag]
		v, err := m.value(in.Members[name], flag, values[flag])
		var notInt *strconv.NumError
		if errors.As(err, &notInt) {
			return nil, "", fmt.Errorf("invalid literal for int() with base 10: '%s'", notInt.Num)
		}
		if err != nil {
			return nil, "", usagef("Error parsing parameter '%s': %s", flag, err)
		}
		input[name] = v
	}
	return input, outFile, nil
}

// value turns an option's text into the parameter's value.
func (m *model) value(ref modelShape, flag, text string) (any, error) {
	s := m.Shapes[ref.Shape]
	// These are converted before a file is read, "integer" after.
	switch s.Type {
	case "long":
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid int value: '%s'", text)
		}
		return n, nil
	case "float", "double":
		n, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid float value: '%s'", text)
		}
		return n, nil
	}
	text, isBytes, err := paramFile(text)
	if err != nil {
		return nil, err
	}
	isComplex := s.Type == "structure" || s.Type == "map" || s.Type == "list"
	if isBytes && s.Type != "blob" && !isComplex {
		return nil, fmt.Errorf("Invalid type for parameter: %q is bytes", text)
	}
	switch {
	case ref.JSONValue || s.JSONValue, isComplex && strings.ContainsAny(firstChar(text), "[{"):
		var v any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			return nil, errors.New("Invalid JSON: " + text)
		}
		return v, nil
	case isComplex:
		// Shorthand, of which only one key=value or key@=value is read.
		key, v, ok := strings.Cut(text, "=")
		if !ok {
			return nil, errors.New("Expected: '=', received: 'EOF' for input: " + text)
		}
		if k, isFile := strings.CutSuffix(key, "@"); isFile {
			key = k
			if v, _, err = paramFile(v); err != nil {
				return nil, err
			}
		}
		return map[string]any{key: v}, nil
	case s.Type == "blob" && (s.Streaming || ref.Streaming):
		b, err := os.ReadFile(text)
		if err != nil {
			return nil, errors.New("Blob values must be a path to a file.")
		}
		return string(b), nil
	case s.Type == "boolean":
		return !strings.HasPrefix(flag, "--no-"), nil
	case s.Type == "integer":
		return strconv.ParseInt(text, 10, 64)
	case s.Type == "timestamp":
		_, notTime := time.Parse(time.RFC3339, text)
		if _, notNumber := strconv.ParseFloat(text, 64); notTime != nil && notNumber != nil {
			return nil, fmt.Errorf("Invalid type for parameter, value: %s, valid types: timestamp-string", text)
		}
	}
	return text, nil
}

func firstChar(s string) string {
	if s = strings.TrimSpace(s); s != "" {
		return s[:1]
	}
	return "-"
}

// paramFile replaces file:// and fileb:// by the content of the file. As text a
// file loses its carriage returns, and is read in the encoding of the locale,
// here ASCII, unless told otherwise.
func paramFile(text string) (content string, isBytes bool, err error) {
	path, isText := strings.CutPrefix(text, "file://")
	if !isText {
		if path, isBytes = strings.CutPrefix(text, "fileb://"); !isBytes {
			return text, false, nil
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false, fmt.Errorf("Unable to load paramfile %s: %w", text, err)
	}
	if isText {
		if os.Getenv("AWS_CLI_FILE_ENCODING") != "UTF-8" && strings.ContainsFunc(string(b), func(r rune) bool { return r > 127 }) {
			return "", false, fmt.Errorf("Unable to load paramfile (%s), text contents could not be decoded.", path)
		}
		return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(b)), false, nil
	}
	return string(b), true, nil
}
