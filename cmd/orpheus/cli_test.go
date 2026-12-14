package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

var cliBinary struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if cliBinary.dir != "" {
		if err := os.RemoveAll(cliBinary.dir); err != nil {
			fmt.Fprintln(os.Stderr, "remove CLI test binary:", err)
			code = 1
		}
	}
	os.Exit(code)
}

func TestCLIEntryPoints(t *testing.T) {
	binary := buildCLI(t)
	workDir := t.TempDir()

	for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}} {
		result := runCLI(t, binary, workDir, nil, args...)
		if result.code != 0 || !strings.Contains(result.stdout, "Usage: orpheus [command]") {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, result.code, result.stdout, result.stderr)
		}
		if result.stderr != "" {
			t.Errorf("%v wrote to stderr: %q", args, result.stderr)
		}
	}

	for _, args := range [][]string{{"--version"}, {"-v"}, {"version"}} {
		result := runCLI(t, binary, workDir, nil, args...)
		if result.code != 0 || result.stdout != "orpheus dev\n" || result.stderr != "" {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, result.code, result.stdout, result.stderr)
		}
	}

	for _, args := range [][]string{{"--does-not-exist"}, {"auth", "typo"}} {
		result := runCLI(t, binary, workDir, nil, args...)
		if result.code != 2 || !strings.Contains(result.stderr, "orpheus:") || !strings.Contains(result.stderr, "Usage: orpheus [command]") {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, result.code, result.stdout, result.stderr)
		}
		if result.stdout != "" {
			t.Errorf("%v wrote to stdout: %q", args, result.stdout)
		}
	}
}

func TestCLIRejectsLocalhostRedirectBeforeAuth(t *testing.T) {
	binary := buildCLI(t)
	workDir := t.TempDir()
	env := map[string]string{
		"ORPHEUS_CONFIG_DIR":   t.TempDir(),
		"SPOTIFY_CLIENT_ID":    "",
		"spotify_client_id":    "",
		"spotify_redirect_uri": "http://localhost:8989/callback",
	}

	for _, args := range [][]string{{"check"}, {"auth", "login"}} {
		result := runCLI(t, binary, workDir, env, args...)
		if result.code != 1 || !strings.Contains(result.stderr, "spotify_redirect_uri cannot use localhost. Use http://127.0.0.1:8989/callback") {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, result.code, result.stdout, result.stderr)
		}
		if strings.Contains(result.stderr, "local credential files") || result.stdout != "" {
			t.Errorf("%v continued past config validation: stdout=%q stderr=%q", args, result.stdout, result.stderr)
		}
	}

	env["spotify_redirect_uri"] = "http://127.0.0.1:8989/callback"
	result := runCLI(t, binary, workDir, env, "check")
	if result.code != 1 || !strings.Contains(result.stderr, "check: local credential files") || !strings.Contains(result.stderr, "catalog API checks skipped") {
		t.Fatalf("default IPv4 redirect did not continue into normal check diagnostics: code=%d stdout=%q stderr=%q", result.code, result.stdout, result.stderr)
	}
}

func TestCheckReportsLocalDiagnosticsWithoutCatalogCredentials(t *testing.T) {
	binary := buildCLI(t)
	configDir := t.TempDir()
	workDir := t.TempDir()
	env := map[string]string{
		"ORPHEUS_CONFIG_DIR":        configDir,
		"ORPHEUS_TOKEN_PATH":        "",
		"orpheus_token_path":        "",
		"SPOTIFY_CLIENT_ID":         "",
		"spotify_client_id":         "",
		"orpheus_crossfade_seconds": "not-a-number",
		"orpheus_config_file":       "",
		"orpheus_theme_file":        "",
		"orpheus_keys_file":         "",
		"orpheus_log_file":          "",
		"ORPHEUS_LOG_FILE":          "",
		"ORPHEUS_IMAGE_PROTOCOL":    "",
		"orpheus_nerd_fonts":        "",
	}
	result := runCLI(t, binary, workDir, env, "check")
	if result.code != 1 {
		t.Fatalf("check code=%d stdout=%q stderr=%q, want missing-catalog-credential exit 1", result.code, result.stdout, result.stderr)
	}
	for _, expected := range []string{
		"orpheus_crossfade_seconds = not-a-number ignored (invalid value)",
		"catalog token.json: missing",
		"playback state.json: missing",
		"presence does not confirm validity or playback readiness",
		"catalog API checks skipped",
	} {
		if !strings.Contains(result.stderr, expected) {
			t.Errorf("check stderr missing %q: %s", expected, result.stderr)
		}
	}
	if result.stdout != "" {
		t.Errorf("check wrote to stdout: %q", result.stdout)
	}

	if err := os.WriteFile(filepath.Join(configDir, "state.json"), []byte("local test state"), 0o600); err != nil {
		t.Fatal(err)
	}
	result = runCLI(t, binary, workDir, env, "check")
	if result.code != 1 || !strings.Contains(result.stderr, "playback state.json: present") {
		t.Fatalf("check with playback-state file: code=%d stderr=%q", result.code, result.stderr)
	}
}

func TestCheckReportsInspectionCauseWithoutLeakingPaths(t *testing.T) {
	binary := buildCLI(t)
	workDir := t.TempDir()
	configDir := t.TempDir()
	credentialParent := filepath.Join(workDir, "private-parent")
	if err := os.WriteFile(credentialParent, []byte("private credential data"), 0o600); err != nil {
		t.Fatal(err)
	}
	credentialPath := filepath.Join(credentialParent, "token.json")
	env := map[string]string{
		"ORPHEUS_CONFIG_DIR":        configDir,
		"ORPHEUS_TOKEN_PATH":        "",
		"orpheus_token_path":        credentialPath,
		"SPOTIFY_CLIENT_ID":         "",
		"spotify_client_id":         "",
		"orpheus_crossfade_seconds": "",
		"orpheus_config_file":       "",
		"orpheus_theme_file":        "",
		"orpheus_keys_file":         "",
		"orpheus_log_file":          "",
		"ORPHEUS_LOG_FILE":          "",
		"ORPHEUS_IMAGE_PROTOCOL":    "",
		"orpheus_nerd_fonts":        "",
	}
	result := runCLI(t, binary, workDir, env, "check")
	if result.code != 1 {
		t.Fatalf("check code=%d stdout=%q stderr=%q, want inspection failure exit 1", result.code, result.stdout, result.stderr)
	}
	if !strings.Contains(result.stderr, "catalog token.json: unable to inspect: not a directory") {
		t.Errorf("check stderr did not report the inspection cause: %q", result.stderr)
	}
	if strings.Contains(result.stderr, credentialParent) || strings.Contains(result.stderr, "private credential data") {
		t.Errorf("check stderr leaked a credential path or content: %q", result.stderr)
	}
	if result.stdout != "" {
		t.Errorf("check wrote to stdout: %q", result.stdout)
	}

	env["ORPHEUS_CONFIG_DIR"] = ""
	env["HOME"] = ""
	env["XDG_CONFIG_HOME"] = ""
	env["orpheus_token_path"] = ""
	result = runCLI(t, binary, workDir, env, "check")
	if result.code != 1 || !strings.Contains(result.stderr, "check: config directory: unable to resolve:") {
		t.Errorf("check config-dir error: code=%d stderr=%q", result.code, result.stderr)
	}
	if !strings.Contains(result.stderr, "$HOME") || !strings.Contains(result.stderr, "defined") {
		t.Errorf("check stderr missing a portable missing-home cause: %q", result.stderr)
	}
	if result.stdout != "" {
		t.Errorf("check wrote to stdout: %q", result.stdout)
	}
}

func buildCLI(t *testing.T) string {
	t.Helper()
	cliBinary.once.Do(func() {
		cliBinary.dir, cliBinary.err = os.MkdirTemp("", "orpheus-cli-test-")
		if cliBinary.err != nil {
			return
		}
		cliBinary.path = filepath.Join(cliBinary.dir, "orpheus")
		command := exec.Command("go", "build", "-o", cliBinary.path, ".")
		command.Dir = "."
		if output, err := command.CombinedOutput(); err != nil {
			cliBinary.err = fmt.Errorf("build CLI: %w\n%s", err, output)
		}
	})
	if cliBinary.err != nil {
		t.Fatal(cliBinary.err)
	}
	return cliBinary.path
}

type cliResult struct {
	code   int
	stdout string
	stderr string
}

func runCLI(t *testing.T, binary, workDir string, overrides map[string]string, args ...string) cliResult {
	t.Helper()
	command := exec.Command(binary, args...)
	command.Dir = workDir
	command.Env = cliEnvironment(overrides, workDir)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	code := 0
	if err != nil {
		var exitError *exec.ExitError
		if !errors.As(err, &exitError) {
			t.Fatalf("run %s: %v", strings.Join(args, " "), err)
		}
		code = exitError.ExitCode()
	}
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func cliEnvironment(overrides map[string]string, home string) []string {
	values := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	values["HOME"] = home
	for key, value := range overrides {
		if value == "" {
			delete(values, key)
		} else {
			values[key] = value
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, fmt.Sprintf("%s=%s", key, values[key]))
	}
	return env
}
