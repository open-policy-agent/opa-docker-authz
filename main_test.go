package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/docker/go-plugins-helpers/authorization"
)

const runMainEnv = "OPA_DOCKER_AUTHZ_TEST_RUN_MAIN"

// TestMain lets TestMainFunction run main() in a child process, because main()
// exits the process. The child is this same test binary with runMainEnv set.
func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) != "" {
		serveUnix = func(_ *authorization.Handler, name string, _ int) error {
			return fmt.Errorf("cannot serve %s", name)
		}
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestNormalizeAllowPath(t *testing.T) {
	tests := []struct {
		input    string
		useConf  bool
		expected string
	}{
		{
			input:    "data.policy.rule",
			useConf:  true,
			expected: "/policy/rule",
		},
		{
			input:    "data.policy.rule",
			useConf:  false,
			expected: "data.policy.rule",
		},
		{
			input:    "/policy/rule",
			useConf:  true,
			expected: "/policy/rule",
		},
		{
			input:    "/policy/rule",
			useConf:  false,
			expected: "data.policy.rule",
		},
		{
			input:    "",
			useConf:  true,
			expected: "",
		},
	}

	for _, tc := range tests {
		t.Run("Normalize allowPath", func(t *testing.T) {
			result := normalizeAllowPath(tc.input, tc.useConf)
			if result != tc.expected {
				t.Errorf("Expected %v, got %v", tc.expected, result)
			}
		})
	}
}

func TestListBindMounts(t *testing.T) {
	dotDotPath := fmt.Sprintf("%s/../../../../", t.TempDir())
	symlinkSourcePath := t.TempDir()
	symlinkTargetPath := fmt.Sprintf("%s/target", t.TempDir())
	err := os.Symlink(symlinkSourcePath, symlinkTargetPath)

	if err != nil {
		t.Fatalf("Failed to symlink '%s' to '%s' - got %v", symlinkSourcePath, symlinkTargetPath, err)
	}

	tests := []struct {
		statement string
		input     string
		expected  []BindMount
	}{
		{
			statement: "parse a simple bind list",
			input:     `{ "HostConfig": { "Binds" : [ "/var:/home", "volume:/var/lib/app:ro" ] } }`,
			expected:  []BindMount{{"/var", false, "/var"}},
		},
		{
			statement: "expand ..",
			input:     fmt.Sprintf(`{ "HostConfig": { "Binds" : [ "%s:/host" ] } }`, dotDotPath),
			expected:  []BindMount{{dotDotPath, false, "/"}},
		},
		{
			statement: "resolve symlinks",
			input:     fmt.Sprintf(`{ "HostConfig": { "Binds" : [ "%s:/host" ] } }`, symlinkTargetPath),
			expected:  []BindMount{{symlinkTargetPath, false, symlinkSourcePath}},
		},
		{
			statement: "parse the readonly attribute",
			input:     `{ "HostConfig": { "Binds" : [ "/var:/home:ro", "/var/lib:/mnt:rw" ] } }`,
			expected:  []BindMount{{"/var", true, "/var"}, {"/var/lib", false, "/var/lib"}},
		},
		{
			statement: "handle when neither bind nor mounts provided",
			input:     `{ "HostConfig": {} }`,
			expected:  []BindMount{},
		},
		{
			statement: "handle an invalid binds list",
			input:     `{ "HostConfig": { "Binds" : null } }`,
			expected:  []BindMount{},
		},
		{
			statement: "handle an empty binds list",
			input:     `{ "HostConfig": { "Binds" : [] } }`,
			expected:  []BindMount{},
		},
		{
			statement: "parse a mount list",
			input: `{ "HostConfig": { "Mounts" : [ 
				{ "Source": "/var", "Target": "/mnt", "Type": "bind" },
				{ "Source": "vol", "Target": "/vol", "Type": "volume", "Labels":{"color":"red"} }
				] } }`,
			expected: []BindMount{{"/var", false, "/var"}},
		},
		{
			statement: "parse a readonly mount list",
			input: `{ "HostConfig": { "Mounts" : [ 
				{ "Source": "/var", "Target": "/mnt", "Type": "bind", "ReadOnly": true },
				{ "Source": "/home", "Target": "/home", "Type": "bind" }
				] } }`,
			expected: []BindMount{{"/var", true, "/var"}, {"/home", false, "/home"}},
		},
		{
			statement: "ignore an invalid mount list",
			input: `{ "HostConfig": { "Mounts" : [ 
				{ "Source": "/var", "Target": "/mnt", "Type": "bind", "ReadOnly": true },
				{ "Source1": "/home", "Target": "/home", "Type": "bind" }
				] } }`,
			expected: []BindMount{{"/var", true, "/var"}},
		},
		{
			statement: "ignore a mount list of the wrong type, whlile reading binds",
			input: `{ "HostConfig": { "Binds": ["/var:/mnt/var:ro","/home:/home"],
				"Mounts" : null } }`,
			expected: []BindMount{{"/var", true, "/var"}, {"/home", false, "/home"}},
		},
		{
			statement: "ignore a mount that is not an object",
			input: `{ "HostConfig": { "Mounts" : [
				"/home:/home",
				{ "Source": "/var", "Target": "/mnt", "Type": "bind" }
				] } }`,
			expected: []BindMount{{"/var", false, "/var"}},
		},
	}

	for _, tc := range tests {
		t.Run("listBindMounts should "+tc.statement, func(t *testing.T) {
			var body map[string]interface{}
			err := json.Unmarshal([]byte(tc.input), &body)
			if err != nil {
				t.Fatalf("Improper JSON input - got %v for '%s'", err, tc.input)
			}

			result := listBindMounts(body)
			if len(result) > 0 && len(tc.expected) > 0 && !reflect.DeepEqual(result, tc.expected) {
				t.Errorf("Expected %v, got %v", tc.expected, result)
			}
		})
	}
}
func TestEvaluate(t *testing.T) {
	tests := []struct {
		name           string
		policyFile     string
		allowPath      string
		request        authorization.Request
		expectedResult bool
		expectedError  bool
		skipPing       bool
	}{
		{
			name:       "PING allowed without evaluating the policy",
			policyFile: "example.rego",
			allowPath:  "data.docker.authz.allow",
			request: authorization.Request{
				RequestMethod: "HEAD",
				RequestURI:    "/_ping",
			},
			expectedResult: true,
			expectedError:  false,
			skipPing:       true,
		},
		{
			name:       "PING denied by the policy when not skipped",
			policyFile: "example.rego",
			allowPath:  "data.docker.authz.allow",
			request: authorization.Request{
				RequestMethod: "HEAD",
				RequestURI:    "/_ping",
			},
			expectedResult: false,
			expectedError:  false,
			skipPing:       false,
		},
		{
			name:       "Policy file OK with GET method",
			policyFile: "testdata/default_allow.rego",
			allowPath:  "data.docker.authz.allow",
			request: authorization.Request{
				RequestMethod: "GET",
				RequestHeaders: map[string]string{
					"Authz-User": "alice",
				},
				RequestURI: "/v1.23/containers/json",
			},
			expectedResult: true,
			expectedError:  false,
		},
		{
			name:       "Container create allowed for user alice",
			policyFile: "example.rego",
			allowPath:  "data.docker.authz.allow",
			request: authorization.Request{
				RequestMethod: "POST",
				RequestURI:    "/v1.47/containers/create",
				RequestBody:   []byte(`{"Image": "busybox"}`),
				RequestHeaders: map[string]string{
					"Content-Type": "application/json",
					"Authz-User":   "alice",
				},
			},
			expectedResult: true,
			expectedError:  false,
		},
		{
			name:       "Container create not allowed for readonly user bob",
			policyFile: "example.rego",
			allowPath:  "data.docker.authz.allow",
			request: authorization.Request{
				RequestMethod: "POST",
				RequestURI:    "/v1.23/containers/create",
				RequestBody:   []byte(`{"Image": "busybox"}`),
				RequestHeaders: map[string]string{
					"Content-Type": "application/json",
					"Authz-User":   "bob",
				},
			},
			expectedResult: false,
			expectedError:  false,
		},
		{
			name:           "Policy file OK with non-GET method",
			policyFile:     "example.rego",
			allowPath:      "data.docker.authz.allow",
			request:        authorization.Request{RequestMethod: "GET"},
			expectedResult: false,
			expectedError:  false,
		},
		{
			name:           "Policy file does not exist",
			policyFile:     "nonexistent.rego",
			allowPath:      "data.docker.authz.allow",
			request:        authorization.Request{RequestMethod: "GET"},
			expectedResult: true, // policy file nonexistent.rego does not exist, failing open and allowing request
			expectedError:  true,
		},
		{
			name:           "Test v0 policy file",
			policyFile:     "testdata/v0.rego",
			allowPath:      "data.docker.authz.allow",
			request:        authorization.Request{RequestMethod: "GET"},
			expectedResult: false,
			expectedError:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plugin := DockerAuthZPlugin{
				policyFile: tc.policyFile,
				allowPath:  tc.allowPath,
				instanceID: "test-instance",
				quiet:      true,
				skipPing:   tc.skipPing,
			}
			ctx := context.Background()
			result, err := plugin.evaluate(ctx, tc.request)
			if (err != nil) != tc.expectedError {
				t.Errorf("Expected error: %v, got: %v", tc.expectedError, err)
			}
			if result != tc.expectedResult {
				t.Errorf("Expected result: %v, got: %v", tc.expectedResult, result)
			}
		})
	}
}

func TestAuthZReq(t *testing.T) {
	tests := []struct {
		name     string
		policy   string
		expected authorization.Response
	}{
		{
			name:     "allowed",
			policy:   "package docker.authz\nallow := true",
			expected: authorization.Response{Allow: true},
		},
		{
			name:     "denied",
			policy:   "package docker.authz\nallow := false",
			expected: authorization.Response{Msg: "request rejected by administrative policy"},
		},
		{
			name:     "denied when the decision is undefined",
			policy:   "package docker.authz",
			expected: authorization.Response{Msg: "request rejected by administrative policy"},
		},
		{
			name: "denied with an error when the decision is not a boolean",
			policy: `package docker.authz
allow := "yes"`,
			expected: authorization.Response{Err: "administrative policy decision invalid"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plugin := DockerAuthZPlugin{
				policyFile: writeFile(t, "policy.rego", tc.policy),
				allowPath:  "data.docker.authz.allow",
				quiet:      true,
			}
			result := plugin.AuthZReq(authorization.Request{RequestMethod: "GET", RequestURI: "/v1.47/info"})
			if result != tc.expected {
				t.Errorf("Expected %+v, got %+v", tc.expected, result)
			}
		})
	}
}

func TestAuthZRes(t *testing.T) {
	result := DockerAuthZPlugin{}.AuthZRes(authorization.Request{})
	if !result.Allow {
		t.Errorf("Expected response to be allowed, got %+v", result)
	}
}

func TestEvaluateDeniesOnBadInput(t *testing.T) {
	invalidBody := authorization.Request{
		RequestMethod:  "POST",
		RequestURI:     "/v1.47/containers/create",
		RequestHeaders: map[string]string{"Content-Type": "application/json"},
		RequestBody:    []byte(`{"Image":`),
	}
	tests := []struct {
		name    string
		plugin  DockerAuthZPlugin
		request authorization.Request
	}{
		{
			name:    "policy file cannot be read",
			plugin:  DockerAuthZPlugin{policyFile: t.TempDir()},
			request: authorization.Request{RequestURI: "/v1.47/info"},
		},
		{
			name:    "invalid body with a policy file",
			plugin:  DockerAuthZPlugin{policyFile: "testdata/default_allow.rego"},
			request: invalidBody,
		},
		{
			name:    "invalid body with a config file",
			plugin:  DockerAuthZPlugin{configFile: "config.yaml"},
			request: invalidBody,
		},
		{
			name:    "invalid URI",
			plugin:  DockerAuthZPlugin{policyFile: "testdata/default_allow.rego"},
			request: authorization.Request{RequestURI: "/%zz"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.plugin.allowPath = "data.docker.authz.allow"
			allowed, err := tc.plugin.evaluate(context.Background(), tc.request)
			if allowed || err == nil {
				t.Errorf("Expected request to be denied with an error, got allowed: %v, error: %v", allowed, err)
			}
		})
	}
}

func TestEvaluateConfigFile(t *testing.T) {
	ctx := context.Background()
	configFile := writeConfig(t, `package docker.authz
allow if input.Method == "GET"
allow := false if input.Method == "DELETE"
text := "yes"`)

	opa, err := initOPA(ctx, configFile)
	if err != nil {
		t.Fatalf("Failed to initialize OPA: %v", err)
	}
	t.Cleanup(func() { opa.Stop(ctx) })

	tests := []struct {
		name          string
		allowPath     string
		method        string
		expected      bool
		expectedError bool
	}{
		{
			name:      "allowed",
			allowPath: "/docker/authz/allow",
			method:    "GET",
			expected:  true,
		},
		{
			name:      "denied",
			allowPath: "/docker/authz/allow",
			method:    "DELETE",
		},
		{
			name:      "denied when the decision is not a boolean",
			allowPath: "/docker/authz/text",
			method:    "GET",
		},
		{
			name:          "denied with an error when the decision is undefined",
			allowPath:     "/docker/authz/allow",
			method:        "POST",
			expectedError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plugin := DockerAuthZPlugin{configFile: configFile, allowPath: tc.allowPath, opa: opa}
			allowed, err := plugin.evaluate(ctx, authorization.Request{RequestMethod: tc.method, RequestURI: "/v1.47/info"})
			if (err != nil) != tc.expectedError {
				t.Errorf("Expected error: %v, got: %v", tc.expectedError, err)
			}
			if allowed != tc.expected {
				t.Errorf("Expected result: %v, got: %v", tc.expected, allowed)
			}
		})
	}
}

func TestDecisionLogging(t *testing.T) {
	allowPolicy := "package docker.authz\nallow := true"
	denyPolicy := "package docker.authz\nallow := false"
	tests := []struct {
		name          string
		policy        string
		quiet         bool
		logOnlyDenied bool
		expectLog     bool
	}{
		{name: "allowed", policy: allowPolicy, expectLog: true},
		{name: "denied", policy: denyPolicy, expectLog: true},
		{name: "quiet", policy: denyPolicy, quiet: true},
		{name: "allowed with log-only-denied", policy: allowPolicy, logOnlyDenied: true},
		{name: "denied with log-only-denied", policy: denyPolicy, logOnlyDenied: true, expectLog: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			plugin := DockerAuthZPlugin{
				policyFile:    writeFile(t, "policy.rego", tc.policy),
				allowPath:     "data.docker.authz.allow",
				quiet:         tc.quiet,
				logOnlyDenied: tc.logOnlyDenied,
			}
			if _, err := plugin.evaluate(context.Background(), authorization.Request{RequestURI: "/v1.47/info"}); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if logged := strings.Contains(buf.String(), `"decision_id"`); logged != tc.expectLog {
				t.Errorf("Expected decision to be logged: %v, got log: %q", tc.expectLog, buf.String())
			}
		})
	}
}

func TestUUID4Error(t *testing.T) {
	reader := rand.Reader
	t.Cleanup(func() { rand.Reader = reader })
	rand.Reader = iotest.ErrReader(errors.New("no entropy"))

	if id, err := uuid4(); err == nil {
		t.Errorf("Expected an error, got id %q", id)
	}
}

func TestInitOPAMissingConfigFile(t *testing.T) {
	_, err := initOPA(context.Background(), filepath.Join(t.TempDir(), "missing.yaml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Expected a not-exist error, got %v", err)
	}
}

func TestMainFunction(t *testing.T) {
	validPolicy := "testdata/default_allow.rego"
	configFile := writeConfig(t, "package docker.authz\nallow := true")

	tests := []struct {
		name           string
		args           []string
		expectedCode   int
		expectedOutput string
	}{
		{
			name:           "version",
			args:           []string{"-version"},
			expectedOutput: "OPA Version:",
		},
		{
			name: "check valid policy",
			args: []string{"-check", "-policy-file", validPolicy},
		},
		{
			name:           "check policy with a syntax error",
			args:           []string{"-check", "-policy-file", writeFile(t, "syntax.rego", "package p\nallow {")},
			expectedCode:   1,
			expectedOutput: "rego_parse_error",
		},
		{
			name:           "check policy with a compile error",
			args:           []string{"-check", "-policy-file", writeFile(t, "compile.rego", "package p\nallow if x == 1")},
			expectedCode:   1,
			expectedOutput: "var x is unsafe",
		},
		{
			name:           "config-file and policy-file together",
			args:           []string{"-config-file", configFile, "-policy-file", validPolicy},
			expectedCode:   1,
			expectedOutput: "Only one of config-file and policy-file arguments allowed",
		},
		{
			name:           "missing config file",
			args:           []string{"-config-file", "missing.yaml"},
			expectedCode:   1,
			expectedOutput: "no such file or directory",
		},
		{
			name:           "socket cannot be created",
			args:           []string{"-config-file", configFile, "-plugin-name", "test-plugin"},
			expectedOutput: "Failed serving on socket: cannot serve test-plugin",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			output, code := runMain(t, tc.args...)
			if code != tc.expectedCode {
				t.Errorf("Expected exit code %d, got %d", tc.expectedCode, code)
			}
			if !strings.Contains(output, tc.expectedOutput) {
				t.Errorf("Expected output to contain %q, got %q", tc.expectedOutput, output)
			}
		})
	}
}

// runMain runs main() in a child process and returns its output and exit code.
func runMain(t *testing.T, args ...string) (string, int) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("Failed to run main: %v", err)
	}
	return string(output), cmd.ProcessState.ExitCode()
}

// writeConfig writes an OPA config file that loads the policy from a local bundle.
func writeConfig(t *testing.T, policy string) string {
	t.Helper()
	bundle := filepath.Dir(writeFile(t, "policy.rego", policy))
	return writeFile(t, "config.yaml", fmt.Sprintf("bundles: {authz: {resource: 'file://%s'}}", bundle))
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("Failed to write '%s' - got %v", path, err)
	}
	return path
}
