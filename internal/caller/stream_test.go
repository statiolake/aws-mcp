package caller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/statiolake/aws-mcp/internal/fakeaws"
)

// streamCLI is a CLI with operations whose response is a stream. tmp is where
// its temporary files are made, secret a file no call may read.
func streamCLI(t *testing.T, mod func(*CLI), rules ...fakeaws.Rule) (c *CLI, f *fakeaws.Fake, tmp, secret string) {
	t.Helper()
	f = fakeaws.New(t, append(rules,
		fakeaws.Rule{Service: "widgets", Operation: "draw-widget", Body: []byte("picture")},
		fakeaws.Rule{Service: "widgets", Operation: "upload-widget", Body: []byte("picture")},
		fakeaws.Rule{Service: "widgets", Operation: "draw-default", Body: []byte("picture")},
	))
	secret = filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp = t.TempDir()
	t.Setenv("TMPDIR", tmp)
	c = newCLI(f, func(c *CLI) {
		c.Profile = "ro"
		if mod != nil {
			mod(c)
		}
	})
	return c, f, tmp, secret
}

func call(c *CLI, service, operation string, params any) (map[string]any, error) {
	p, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	out, err := c.Call(context.Background(), &Request{Service: service, Operation: operation, Params: p})
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(out, &m)
}

func wantEmpty(t *testing.T, dir string) {
	t.Helper()
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 0 {
		t.Errorf("temporary files left: %v %v", left, err)
	}
}

type object = map[string]any

func TestStreamedResponse(t *testing.T) {
	binary := []byte{0, 1, 0xff, 0xfe}
	c, _, tmp, _ := streamCLI(t, nil,
		fakeaws.Rule{Service: "s3api", Operation: "get-object", Match: object{"Key": "text"},
			Stdout: object{"ContentLength": 9007199254740993, "ContentType": "text/plain"}, Body: []byte("héllo\r\n")},
		fakeaws.Rule{Service: "s3api", Operation: "get-object", Match: object{"Key": "binary"}, Body: binary},
		fakeaws.Rule{Service: "s3api", Operation: "get-object", Match: object{"Key": "empty"}, Stdout: object{"ContentLength": 0}},
		fakeaws.Rule{Service: "s3api", Operation: "get-object", Exit: 254,
			Stderr: "\naws: [ERROR]: An error occurred (NoSuchKey) when calling the GetObject operation: The specified key does not exist.\n"},
		fakeaws.Rule{Service: "lambda", Operation: "invoke", Match: object{"Payload": `{"a":1}`, "InvocationType": "RequestResponse"},
			Stdout: object{"StatusCode": 200}, Body: []byte(`{"b":2}`)},
	)
	for key, want := range map[string]object{
		"text":   {"ContentLength": 9007199254740993, "ContentType": "text/plain", "Body": "héllo\r\n"},
		"binary": {"Body": base64.StdEncoding.EncodeToString(binary), "BodyEncoding": "base64"},
		"empty":  {"ContentLength": 0, "Body": ""},
	} {
		got, err := c.Call(context.Background(), &Request{Service: "s3", Operation: "get_object", Params: json.RawMessage(`{"Bucket":"b","Key":"` + key + `"}`)})
		if w, _ := json.Marshal(want); err != nil || string(got) != string(w) {
			t.Errorf("%s: %s %v, want %s", key, got, err, w)
		}
	}
	_, err := call(c, "s3", "GetObject", object{"Bucket": "b", "Key": "none"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "NoSuchKey" || ae.Operation != "GetObject" {
		t.Errorf("err = %v", err)
	}
	got, err := call(c, "lambda", "Invoke", object{"FunctionName": "f", "InvocationType": "RequestResponse", "Payload": `{"a":1}`})
	if err != nil || !reflect.DeepEqual(got, object{"StatusCode": 200.0, "Payload": `{"b":2}`}) {
		t.Errorf("Invoke = %v, %v", got, err)
	}
	if got, err := call(c, "widgets", "DrawDefault", nil); err != nil || got["Picture"] != "picture" {
		t.Errorf("DrawDefault = %v, %v", got, err)
	}
	wantEmpty(t, tmp)
}

// TestStreamParamsArriveAsSent: the CLI reads files for some option values.
// What a caller sends must reach the service as it is, wherever it stands.
func TestStreamParamsArriveAsSent(t *testing.T) {
	c, f, tmp, secret := streamCLI(t, nil)
	texts := []string{
		"file://" + secret, "fileb://" + secret, "FILE://" + secret, "file:" + secret, "http://localhost/x", "https://localhost/x", "s3://b/k",
		"file://" + secret + "\nsecond line\n", "@" + secret, "Title@=file://" + secret, secret, "~/x", "$HOME", "${HOME}",
		"-x", "--profile=admin", "--", "", " ", " file://" + secret, "=", "a=b,c=d", `{"a":1}`, "[1]", `"quoted"`, `\`,
		"line\nline\n", "dos\r\nline\r", "nul\x00nul", "日本語 é", "file://日本語", strings.Repeat("long ", 40_000), strings.Repeat("less", 10_000),
	}
	var want []object
	send := func(operation string, params object) {
		t.Helper()
		if out, err := call(c, "widgets", operation, params); err != nil || out["Picture"] != "picture" {
			t.Errorf("%.200v: %v %v", params, out, err)
			return
		}
		want = append(want, params)
	}
	for _, s := range texts {
		send("DrawWidget", object{
			"Name": s, "Image": s, "Context": s,
			"Frame":  object{"Title": s, "Inner": object{"Title": s, "Icon": s}},
			"Border": object{"Title": s},
			"Labels": object{"key": s, s: "value"},
			"Layers": []any{s},
			"Frames": []any{object{"Title": s}, object{"Icon": s}},
		})
		send("UploadWidget", object{"Content": s})
	}
	// The other kinds, and the ways a value can be nothing.
	send("DrawWidget", object{"Name": "n", "Outline": true, "Width": 5.0, "Radius": -7.0, "Zoom": 0.25, "Since": "1700000000", "Context": object{"a": []any{1.0, nil}}})
	send("DrawWidget", object{"Name": "n", "Outline": false, "Since": "2024-01-01T00:00:00Z", "Width": 0.0, "Zoom": -3.0, "Frame": object{}, "Labels": object{}, "Layers": []any{}, "Context": nil})

	calls := f.Calls()
	if len(calls) != len(want) {
		t.Fatalf("%d calls, want %d", len(calls), len(want))
	}
	for i, inv := range calls {
		if !reflect.DeepEqual(inv.Input, want[i]) {
			t.Errorf("sent    %.600q\narrived %.600q", want[i], inv.Input)
		}
		if inv.Profile != "ro" {
			t.Errorf("profile %q for %.200q", inv.Profile, want[i])
		}
		size := 0
		for _, a := range inv.Args {
			size += len(a)
		}
		if size > inlineParamLimit+4096 {
			t.Errorf("a command line of %d bytes", size)
		}
	}
	// A time that is none is refused by the CLI, which has not read the file.
	for _, scheme := range []string{"file://", "fileb://"} {
		_, err := call(c, "widgets", "DrawWidget", object{"Name": "n", "Since": scheme + secret})
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeParamValidation || !strings.Contains(ae.Message, scheme+secret) || strings.Contains(ae.Message, "SECRET") {
			t.Errorf("Since: %v", err)
		}
	}
	wantEmpty(t, tmp)
}

// TestStreamParamsRefused: what the CLI cannot be given for certain is refused
// before it is started, and the message says why.
func TestStreamParamsRefused(t *testing.T) {
	c, f, tmp, secret := streamCLI(t, nil)
	file := "file://" + secret
	for _, tc := range []struct {
		params object
		want   string
	}{
		// Not the type of the parameter; for some the CLI would read the file.
		{object{"Frame": "Title@=" + file}, "Frame must be an object"},
		{object{"Frame": file}, "Frame must be an object"},
		{object{"Frame": []any{}}, "Frame must be an object"},
		{object{"Border": "Title@=" + file}, "Border must be an object"}, // by the extras of the model
		{object{"Labels": "a@=" + file}, "Labels must be an object"},
		{object{"Layers": "a@=" + file}, "Layers must be a list"},
		{object{"Layers": object{}}, "Layers must be a list"},
		{object{"Frames": "Title@=" + file}, "Frames must be a list"},
		{object{"Width": file}, "Width must be a whole number"},
		{object{"Width": 1.5}, "Width must be a whole number"},
		{object{"Width": json.RawMessage("1e3")}, "Width must be a whole number"},
		{object{"Radius": "7"}, "Radius must be a whole number"},
		{object{"Zoom": file}, "Zoom must be a number"},
		{object{"Outline": file}, "Outline must be true or false"},
		{object{"Outline": "false"}, "Outline must be true or false"},
		{object{"Since": true}, "Since must be a time"},
		{object{"Name": true}, "Name must be a string"},
		{object{"Name": 5}, "Name must be a string"},
		{object{"Name": nil}, "Name must be a string"},
		{object{"Image": object{"a": 1}}, "Image must be a string with the content"},
		// A file is the only way for these, and it would change them.
		{object{"Name": file + "\r\n"}, "Name cannot be given to the AWS CLI unchanged"},
		{object{"Name": "\x00\r"}, "Name cannot be given to the AWS CLI unchanged"},
		{object{"Name": strings.Repeat("x\r", inlineParamLimit)}, "Name cannot be given to the AWS CLI unchanged"},
		// The CLI would take the option for one of its own.
		{object{"Profile": "admin"}, "take --profile for its own --profile"},
		{object{"Endpoint": "http://localhost"}, "take --endpoint for its own --endpoint-url"},
		{object{"Paginate": false}, "take --paginate for its own --no-paginate"},
		// Not a parameter: a name is never made an option.
		{object{"--profile": "admin"}, `unknown parameter "--profile"; the operation takes: Border, Context, Endpoint, Frame,`},
		{object{"profile": "admin"}, `unknown parameter "profile"`},
		{object{"name": "x"}, `unknown parameter "name"`},
		{object{"Name=x --profile": "admin"}, `unknown parameter "Name=x --profile"`},
		{object{"": "x"}, `unknown parameter ""`},
	} {
		if _, ok := tc.params["Name"]; !ok {
			tc.params["Name"] = "n"
		}
		_, err := call(c, "widgets", "DrawWidget", tc.params)
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeParamValidation || !strings.Contains(ae.Message, tc.want) || !strings.Contains(ae.Message, "nothing was run") {
			t.Errorf("%.200v: %v", tc.params, err)
		}
	}
	for _, params := range []any{nil, object{}, object{"Width": 1}} {
		if _, err := call(c, "widgets", "DrawWidget", params); err == nil || !strings.Contains(err.Error(), "missing required parameter Name") {
			t.Errorf("%v: %v", params, err)
		}
	}
	if _, err := call(c, "widgets", "DrawDefault", object{"Name": "x"}); err == nil || !strings.Contains(err.Error(), "takes no parameters") {
		t.Errorf("DrawDefault: %v", err)
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Fatalf("the CLI was started: %+v", calls)
	}
	wantEmpty(t, tmp)
}

// TestStreamLimit: a response longer than the limit is an error that says what
// to do, and is not written to disk whole.
func TestStreamLimit(t *testing.T) {
	c, f, tmp, _ := streamCLI(t, func(c *CLI) { c.MaxBodyBytes, c.Timeout = 5, 10*time.Second },
		fakeaws.Rule{Service: "s3api", Operation: "get-object", Match: object{"Key": "endless"}, Body: []byte("0123456789"), Endless: true},
		fakeaws.Rule{Service: "s3api", Operation: "get-object", Match: object{"Key": "exact"}, Body: []byte("hello")},
		fakeaws.Rule{Service: "s3api", Operation: "get-object", Match: object{"Key": "over"}, Body: []byte("hello!")},
	)
	if out, err := call(c, "s3", "GetObject", object{"Bucket": "b", "Key": "exact"}); err != nil || out["Body"] != "hello" {
		t.Errorf("%v %v", out, err)
	}
	for _, key := range []string{"over", "endless"} {
		start := time.Now()
		_, err := call(c, "s3", "GetObject", object{"Bucket": "b", "Key": key})
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeCLI || !strings.Contains(ae.Message, "the call was made, but Body in its response is longer than 5 bytes") ||
			!strings.Contains(ae.Message, `Range="bytes=0-4"`) || !strings.Contains(ae.Message, "--max-body") {
			t.Errorf("%s: %v", key, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s took %v", key, d)
		}
	}
	// The endless one was stopped: it has not come to its end and its log line.
	if calls := f.Calls(); len(calls) != 2 {
		t.Errorf("%d calls ended, want 2", len(calls))
	}
	wantEmpty(t, tmp)
}

// TestStreamFiles: the files of a call are in a directory of ours that nobody
// else can open, and are gone when the call is cancelled.
func TestStreamFiles(t *testing.T) {
	c, _, tmp, _ := streamCLI(t, func(c *CLI) { c.MaxBodyBytes = 1 << 40 },
		fakeaws.Rule{Service: "lambda", Operation: "invoke", Body: []byte("x"), Endless: true})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		_, err := c.Call(ctx, &Request{Service: "lambda", Operation: "Invoke", Params: json.RawMessage(`{"FunctionName":"../../f","Payload":"secret payload"}`)})
		done <- err
	}()
	var files []string
	for deadline := time.Now().Add(10 * time.Second); len(files) < 2 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		files, _ = filepath.Glob(filepath.Join(tmp, "*", "*"))
	}
	if len(files) != 2 {
		t.Fatalf("files = %v", files)
	}
	for _, p := range append(files, filepath.Dir(files[0])) {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: %v %v", p, fi.Mode(), err)
		}
	}
	cancel()
	select {
	case err := <-done:
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeTimeout {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call goes on")
	}
	wantEmpty(t, tmp)
}

// TestStreamedOperations: which operations have a streamed response, and what
// they take, is what the installed CLI says.
func TestStreamedOperations(t *testing.T) {
	c, f, _, _ := streamCLI(t, nil,
		fakeaws.Rule{Service: "s3api", Operation: "select-object-content"},
		// A command of the CLI's own in the place of an API operation.
		fakeaws.Rule{Service: "widgets", Operation: "shadowed-widget", NotAPI: true},
	)
	ctx := context.Background()
	sk, err := c.Skeleton(ctx, "widgets", "DrawWidget")
	const want = `{"Border":{"Icon":null,"Inner":{},"Title":""},"Context":"","Endpoint":"","Frame":{"Icon":null,"Inner":{},"Title":""},"Frames":[{"Icon":null,"Inner":{},"Title":""}],"Image":null,` +
		`"Labels":{"KeyName":""},"Layers":[""],"Name":"","Outline":true,"Paginate":true,"Profile":"","Radius":0,"Since":"1970-01-01T00:00:00","Token":"","Width":0,"Zoom":0}`
	if err != nil || string(sk) != want {
		t.Errorf("Skeleton = %s, %v\nwant %s", sk, err, want)
	}
	if sk, err = c.Skeleton(ctx, "widgets", "DrawDefault"); err != nil || string(sk) != "{}" {
		t.Errorf("Skeleton = %s, %v", sk, err)
	}
	// The CLI is asked once: two questions for each.
	if _, err = c.Skeleton(ctx, "widgets", "draw_widget"); err != nil || len(f.Invocations()) != 4 {
		t.Errorf("%d runs of the CLI for 2 operations, want 4 (%v)", len(f.Invocations()), err)
	}
	for entry, err := range everyEntry(c, "widgets", "ShadowedWidget") {
		if err == nil || !strings.Contains(err.Error(), "is not an API operation") {
			t.Errorf("%s: %v", entry, err)
		}
	}
	for entry, err := range everyEntry(c, "s3", "SelectObjectContent") {
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeInvalidOperation || !strings.Contains(ae.Message, "is an API operation that this server cannot run") || !strings.Contains(ae.Message, "event stream") {
			t.Errorf("%s: %v", entry, err)
		}
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("calls = %+v", calls)
	}
}

// TestStreamWithoutModel: a CLI that does not say what an operation takes is not
// guessed about.
func TestStreamWithoutModel(t *testing.T) {
	for content, want := range map[string]string{"": "EOF", `{}`: "lists no global options"} {
		c, f, _, _ := streamCLI(t, nil)
		if err := os.WriteFile(filepath.Join(f.Models, "cli.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := call(c, "widgets", "DrawWidget", object{"Name": "n"})
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeInvalidOperation || !strings.Contains(ae.Message, "cannot run") || !strings.Contains(ae.Message, want) {
			t.Errorf("%q: %v", content, err)
		}
		if len(f.Calls()) != 0 {
			t.Errorf("%q: the call was made", content)
		}
	}

	// A log that names no model, or more than one.
	event := "Event building-argument-table.widgets.draw-widget: calling handler"
	line := "Loading JSON file: /x/widgets/2020-01-01/service-2.json\n"
	for log, want := range map[string]string{
		event: "names 0 service models", line + line + event: "names 2 service models",
	} {
		if runtime.GOOS == "windows" {
			break // no sh
		}
		sh := filepath.Join(t.TempDir(), "aws")
		if err := os.WriteFile(sh, []byte("#!/bin/sh\ncat >&2 <<'E'\nLoading JSON file: /x/cli.json\n"+log+"\nE\nexit 252\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := NewCLI(CLI{Path: sh}).checkOperation(context.Background(), "widgets", "DrawWidget"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %s", err, want)
		}
	}

	var m serviceModel
	const model = `{"operations":{"DrawWidget":{"output":{"shape":"Gone"}},"Odd":{"input":{"shape":"In"},"output":{"shape":"Out"}}},` +
		`"shapes":{"In":{"type":"structure","members":{"Kind":{"shape":"Kind"},"Lost":{"shape":"Gone"}}},"Kind":{"type":"newkind"},"Out":{"type":"structure","members":{"B":{"shape":"B"}},"payload":"B"},"B":{"type":"blob"}}}`
	file := filepath.Join(t.TempDir(), "service-2.json.gz") // as botocore's own packages have it
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	w.Write([]byte(model))
	w.Close()
	if err := errors.Join(os.WriteFile(file, gz.Bytes(), 0o600), readJSON(file, &m)); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"draw-widget": "not one stream of bytes", "other": "does not have it"} {
		if err := m.describe(&operation{name: name}, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	op := &operation{name: "odd"}
	if err := m.describe(op, nil); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"Kind", "Lost"} {
		if args, err := op.stream.options(map[string]json.RawMessage{p: json.RawMessage(`"x"`)}, &callDir{}); err == nil || !strings.Contains(err.Error(), "type this server does not know") {
			t.Errorf("%s: %v %v", p, args, err)
		}
	}
}
