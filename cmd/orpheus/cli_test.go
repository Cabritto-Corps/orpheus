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
	"testing"
)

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

func buildCLI(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "orpheus")
	command := exec.Command("go", "build", "-o", binary, ".")
	command.Dir = "."
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	return binary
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
	command.Env = cliEnvironment(overrides)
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

func cliEnvironment(overrides map[string]string) []string {
	values := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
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
