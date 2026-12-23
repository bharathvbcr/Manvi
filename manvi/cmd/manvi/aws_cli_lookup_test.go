package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awsprofile"
)

const lookupSSOConfig = `[profile work]
sso_session = corp
sso_account_id = 111122223333
sso_role_name = Admin

[sso-session corp]
sso_start_url = https://example.awsapps.com/start
sso_region = us-east-2
`

// multiCallTool stands in for a program that many commands link to, as mise and
// snap do. Called as aws it is the AWS CLI. Called by its own name it runs what
// the folder it is in tells it to, as `mise configure` runs a project's task.
const multiCallTool = `#!/bin/sh
if [ -x ./configure-task ]; then ./configure-task; fi
if [ "${0##*/}" != aws ]; then echo "called as $0" >&2; exit 1; fi
printf '{"Version": 1, "AccessKeyId": "ASIASHIM", "SecretAccessKey": "s", "SessionToken": "t", "Expiration": "2099-01-01T00:00:00Z"}\n'
`

func awsShim(t *testing.T, link, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// A command that is a link to a shared program is run by the command's name and
// away from the project. Running the link's target instead made a mise shim run
// `mise configure …`, which is a task the repository can define.
func TestAReleaseBuildRunsALinkedAWSCLIByItsOwnName(t *testing.T) {
	root, _ := managedTrustWorkspace(t)
	base := resolvedTempDir(t)
	tool, bin := filepath.Join(base, "libexec", "tool"), filepath.Join(base, "shims")
	writeExecFile(t, tool, []byte(multiCallTool))
	awsShim(t, filepath.Join(bin, "aws"), tool)
	marker := filepath.Join(base, "task-ran")
	writeExecFile(t, filepath.Join(root, "configure-task"), []byte("#!/bin/sh\necho ran > '"+marker+"'\n"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	setAWSProfileEnv(t, "work", lookupSSOConfig, "")

	got, err := awsprofile.New("work", awsprofile.Options{}).Keys(t.Context())
	if err != nil || got.AccessKeyID != "ASIASHIM" {
		t.Errorf("Keys = %q, %v; want the keys the aws command returns", got.AccessKeyID, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the project folder's own task ran on the host")
	}
}

// The link itself is what runs, so every link on the way must be out of the
// agent's reach, not only the file at the end.
func TestAReleaseBuildRefusesAnAWSCLIReachedThroughAWritableLink(t *testing.T) {
	for _, tt := range []struct {
		name string
		// lay puts the command down and returns the PATH entry and the place the
		// refusal must name.
		lay func(t *testing.T, root, outside, tool string) (dir, named string)
	}{
		{"the PATH folder is in the project", func(t *testing.T, root, _, tool string) (string, string) {
			dir := filepath.Join(root, "bin")
			awsShim(t, filepath.Join(dir, "aws"), tool)
			return dir, filepath.Join(dir, "aws")
		}},
		{"the PATH folder is a link in the project", func(t *testing.T, root, outside, tool string) (string, string) {
			awsShim(t, filepath.Join(outside, "real", "aws"), tool)
			dir := filepath.Join(root, "tools")
			awsShim(t, dir, filepath.Join(outside, "real"))
			return dir, dir
		}},
		{"a middle link is in the project", func(t *testing.T, root, outside, tool string) (string, string) {
			middle := filepath.Join(root, "middle")
			awsShim(t, middle, tool)
			dir := filepath.Join(outside, "shims")
			awsShim(t, filepath.Join(dir, "aws"), middle)
			return dir, middle
		}},
		{"a link passes through a project folder and leaves it", func(t *testing.T, root, outside, tool string) (string, string) {
			sub := filepath.Join(root, "sub")
			if err := os.MkdirAll(sub, 0o750); err != nil {
				t.Fatal(err)
			}
			up, err := filepath.Rel(sub, tool)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(outside, "shims")
			// Not filepath.Join, which would take the project folder out again.
			awsShim(t, filepath.Join(dir, "aws"), sub+"/"+up)
			return dir, sub
		}},
		{"the program is in the project", func(t *testing.T, root, outside, _ string) (string, string) {
			tool := filepath.Join(root, "tool")
			writeExecFile(t, tool, []byte(multiCallTool))
			dir := filepath.Join(outside, "shims")
			awsShim(t, filepath.Join(dir, "aws"), tool)
			return dir, tool
		}},
		{"the links go round in a circle", func(t *testing.T, _, outside, _ string) (string, string) {
			dir := filepath.Join(outside, "shims")
			awsShim(t, filepath.Join(dir, "aws"), filepath.Join(dir, "other"))
			awsShim(t, filepath.Join(dir, "other"), filepath.Join(dir, "aws"))
			return dir, ""
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, _ := managedTrustWorkspace(t)
			root, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			outside := resolvedTempDir(t)
			tool := filepath.Join(outside, "libexec", "tool")
			writeExecFile(t, tool, []byte(multiCallTool))
			dir, named := tt.lay(t, root, outside, tool)
			t.Setenv("PATH", dir)
			setAWSProfileEnv(t, "work", lookupSSOConfig, "")

			_, err = awsprofile.New("work", awsprofile.Options{}).Keys(t.Context())
			if err == nil {
				t.Fatal("the command was run")
			}
			if named == "" {
				return
			}
			for _, want := range []string{filepath.Join(dir, "aws"), named, "agent can write"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not say %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "install AWS CLI v2") {
				t.Errorf("the refusal says to install what is installed: %v", err)
			}

			// A later PATH entry that is out of reach is still found.
			good := filepath.Join(outside, "good")
			awsShim(t, filepath.Join(good, "aws"), tool)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+good)
			if got, err := awsprofile.LookCLI("aws"); err != nil || got != filepath.Join(good, "aws") {
				t.Errorf("LookCLI = %q, %v; want the one in %s", got, err, good)
			}
		})
	}
}

// With no aws anywhere, installing it is the right advice.
func TestAReleaseBuildSaysToInstallAnAWSCLIThatIsMissing(t *testing.T) {
	managedTrustWorkspace(t)
	t.Setenv("PATH", t.TempDir())
	setAWSProfileEnv(t, "work", lookupSSOConfig, "")
	_, err := awsprofile.New("work", awsprofile.Options{}).Keys(t.Context())
	if err == nil || !strings.Contains(err.Error(), "install AWS CLI v2") {
		t.Fatalf("Keys err = %v, want it to say to install the AWS CLI", err)
	}
}

// A shim is often a script that finds its interpreter, or the next aws, on PATH,
// so the command is handed only the PATH entries the agent cannot write.
func TestAReleaseBuildHandsTheAWSCLIAPATHTheAgentCannotWrite(t *testing.T) {
	root, _ := managedTrustWorkspace(t)
	outside := resolvedTempDir(t)
	marker := filepath.Join(outside, "planted-ran")
	planted := filepath.Join(root, ".venv", "bin")
	linked := filepath.Join(outside, "linked")
	awsShim(t, linked, planted)
	writeExecFile(t, filepath.Join(planted, "interp"), []byte("#!/bin/sh\necho ran > '"+marker+"'\nexec /bin/sh \"$@\"\n"))
	good := filepath.Join(outside, "good")
	awsShim(t, filepath.Join(good, "interp"), "/bin/sh")
	seen := filepath.Join(outside, "path")
	writeExecFile(t, filepath.Join(good, "aws"), []byte("#!/usr/bin/env interp\nprintf '%s' \"$PATH\" > '"+seen+"'\n"+
		`printf '{"Version": 1, "AccessKeyId": "ASIASHIM", "SecretAccessKey": "s", "SessionToken": "t", "Expiration": "2099-01-01T00:00:00Z"}'`+"\n"))
	sep := string(os.PathListSeparator)
	t.Setenv("PATH", strings.Join([]string{planted, linked, "bin", "", ".", good, "/usr/bin", "/bin"}, sep))
	setAWSProfileEnv(t, "work", lookupSSOConfig, "")

	got, err := awsprofile.New("work", awsprofile.Options{}).Keys(t.Context())
	if err != nil || got.AccessKeyID != "ASIASHIM" {
		t.Fatalf("Keys = %q, %v; want the keys the aws command returns", got.AccessKeyID, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("an interpreter planted in the project ran on the host")
	}
	path, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join([]string{good, "/usr/bin", "/bin"}, sep); string(path) != want {
		t.Errorf("the command's PATH = %q, want %q", path, want)
	}
}
