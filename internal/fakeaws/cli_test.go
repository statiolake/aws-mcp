package fakeaws

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	MaybeRun()
	os.Exit(m.Run())
}

// TestLikeTheRealCLI: command lines that the AWS CLI 2.44.6 refuses, or reads
// in a way one may not expect, with what it answered.
func TestLikeTheRealCLI(t *testing.T) {
	echo := func(service, operation string) Rule {
		return Rule{Service: service, Operation: operation, Echo: true}
	}
	f := New(t, []Rule{echo("s3api", "get-object"), echo("lambda", "invoke"), echo("widgets", "draw-widget"), echo("widgets", "upload-widget"),
		echo("ec2", "describe-vpcs"), {Service: "configure", Operation: "list-profiles", NotAPI: true}})
	dir := t.TempDir()
	out, file := filepath.Join(dir, "out"), filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("a\r\nb"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args string
		exit int
		want string // in stderr, or in stdout when the call is made
	}{
		// An operation whose response goes to a file knows no JSON input.
		{`s3api get-object ` + out + ` --cli-input-json {"Bucket":"b","Key":"k"}`, 252, "the following arguments are required: --bucket, --key"},
		{`s3api get-object ` + out + ` --bucket=b --key=k --cli-input-json {}`, 252, "Unknown options: --cli-input-json, {}"},
		{`s3api get-object --generate-cli-skeleton input`, 252, "the following arguments are required: --bucket, --key"},
		{`lambda invoke --function-name=f --generate-cli-skeleton input`, 252, "Unknown options: --generate-cli-skeleton"},
		{`lambda invoke --function-name=f`, 252, "the following arguments are required: outfile"},
		{`lambda invoke ` + out + ` more --function-name=f`, 252, "Unknown options: more"},
		{`lambda invoke ` + out + ` --function-name=f --nosuch=x`, 252, "Unknown options: --nosuch=x"},
		{`lambda invoke ` + dir + `/none/out --function-name=f`, 255, "o such file or directory"},
		{`s3api get-object ` + out + ` --bucket=b --key=k --part-number=1.5`, 255, "invalid literal for int() with base 10: '1.5'"},
		{`s3api get-object ` + out + ` --bucket=b --key=k --if-modified-since=x`, 252, "Invalid type for parameter"},
		{`widgets draw-widget ` + out + ` --name=n --radius=file://` + file, 252, "invalid int value: 'file://"},
		{`widgets draw-widget ` + out + ` --name=n --zoom=file://` + file, 252, "invalid float value: 'file://"},
		{`widgets draw-widget ` + out + ` --name=n --width=file://` + file, 255, "invalid literal for int() with base 10: 'a"},
		{`widgets draw-widget ` + out + ` --name=n --outline=false`, 252, "ignored explicit argument 'false'"},
		{`widgets draw-widget ` + out + ` --name=n --frame=x`, 252, "Expected: '=', received: 'EOF'"},
		{`widgets upload-widget ` + out + ` --content=text`, 252, "Blob values must be a path to a file."},
		{`ec2 describe-vpcs more --cli-input-json {}`, 252, "Unknown options: more"},
		{`ec2 describe-vpcs --cli-input-json {`, 252, "Invalid JSON"},
		{`ec2 describe-vpcs --cli-input-json {} --c=x`, 252, "ambiguous option: --c=x could match"},
		{`ec2 describe-vpcs --cli-input-json {} --region --debug`, 252, "argument --region: expected one argument"},
		{`ec2 no-such --cli-input-json {}`, 252, "Found invalid choice 'no-such'"},
		{`configure list-profiles --generate-cli-skeleton input`, 252, "Unknown options: --generate-cli-skeleton, input"},
		// The values it does not take literally, and options by their beginning.
		{`s3api get-object ` + out + ` --bucket=b --key=file://` + file, 0, `"Key": "a\nb"`},
		{`s3api get-object ` + out + ` --bucket=b --key=fileb://` + file, 252, "Invalid type for parameter"},
		{`s3api get-object ` + out + ` --bucket=b --key=file://` + dir + `/none`, 252, "Unable to load paramfile"},
		{`lambda invoke ` + out + ` --function-name=f --payload=fileb://` + file, 0, `"Payload": "a\r\nb"`},
		{`widgets upload-widget ` + out + ` --content=` + file, 0, `"Content": "a\r\nb"`},
		{`widgets draw-widget ` + out + ` --name=n --frame=Title@=file://` + file, 0, `"Title": "a\nb"`},
		{`widgets draw-widget ` + out + ` --name=n --layers=["file://` + file + `"]`, 0, `"file://` + file + `"`},
		{`s3api get-object ` + out + ` --bucket=b --key=k --prof=dev`, 0, `"profile": "dev"`},
		{`ec2 describe-vpcs --cli-input-json file://` + file, 252, "Invalid JSON"},
	} {
		cmd := exec.Command(f.Path, strings.Split(tc.args, " ")...)
		cmd.Env = append(os.Environ(), f.Env...)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		cmd.Run()
		got := stderr.String()
		if tc.exit == 0 {
			got = stdout.String()
		}
		if code := cmd.ProcessState.ExitCode(); code != tc.exit || !strings.Contains(got, tc.want) {
			t.Errorf("aws %s\nexit %d, want %d with %q:\n%s%s", tc.args, code, tc.exit, tc.want, stdout.String(), stderr.String())
		}
	}
}
