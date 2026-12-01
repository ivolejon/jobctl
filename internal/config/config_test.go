package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.toml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestErrorsWithLocations(t *testing.T) {
	path := fixture(t, `unknown = 1
[jobs."broken"]
"unexpected" = true
schedule = "daily 25:00"
timeout = 'soon'
[jobs.other.env]
VALUE = true
`)
	err := Validate(path)
	if err == nil {
		t.Fatal("invalid TOML accepted")
	}
	want := map[int]string{1: "unknown field", 2: "command: required", 3: "unexpected: unknown field", 4: "schedule:", 5: "timeout:", 6: "command: required", 7: "env:"}
	for line, fragment := range want {
		found := false
		for _, s := range strings.Split(err.Error(), "\n") {
			if strings.HasPrefix(s, fmt.Sprintf("%s:%d:", path, line)) && strings.Contains(s, fragment) {
				found = true
			}
		}
		if !found {
			t.Errorf("missing line %d (%s) in:\n%s", line, fragment, err)
		}
	}
}

func TestInvalidInlineAndSyntax(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`jobs = { demo = { command = "ok", TIMEOUT = "1s" } }`, "TIMEOUT: unknown field"},
		{"[Jobs.demo]\ncommand = 'ok'", `unknown field "Jobs"`},
		{"[jobs.demo]\ncommand = ???", "invalid TOML"},
	} {
		path := fixture(t, tc.input)
		if err := Validate(path); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), path+":") {
			t.Fatalf("got %v; want %q", err, tc.want)
		}
	}
}

func TestDefaultsAndEnvFile(t *testing.T) {
	path := fixture(t, "[jobs.demo]\ncommand = 'exit 0'\nenv_file = '~/environment'\nenv = {OVERRIDE = 'from-toml'}\n")
	dir := filepath.Dir(path)
	t.Setenv("HOME", dir)
	envPath := filepath.Join(dir, "environment")
	if err := os.WriteFile(envPath, []byte("# comment\n\nOVERRIDE=from-file\nLITERAL=$(touch unwanted) # text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	j := cfg.Jobs["demo"]
	if j.Cwd != dir || j.Timeout != time.Hour || j.KillGrace != 30*time.Second || j.RetentionDays != 30 || !j.Enabled || len(j.Locks) != 1 || j.Locks[0] != "demo" {
		t.Fatalf("bad defaults: %+v", j)
	}
	env, err := cfg.Environment(j)
	if err != nil {
		t.Fatal(err)
	}
	if env["OVERRIDE"] != "from-toml" || env["LITERAL"] != "$(touch unwanted) # text" {
		t.Fatalf("bad env parsing: %v", env)
	}
	if err = os.WriteFile(envPath, []byte("private-value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = Validate(path); err == nil || !strings.Contains(err.Error(), path+":3:") || !strings.Contains(err.Error(), envPath+":1:") || strings.Contains(err.Error(), "private-value") {
		t.Fatalf("bad env-file error: %v", err)
	}
}

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadAllLetsTheLaterFileReplaceAJob(t *testing.T) {
	dir := t.TempDir()
	base := writeFile(t, dir, "jobs.toml", "[jobs.demo]\ncommand = \"base\"\n[jobs.keep]\ncommand = \"keep\"\n")
	local := writeFile(t, dir, "jobs.local.toml", "[jobs.demo]\ncommand = \"local\"\nenabled = false\n")
	cfg, err := LoadAll([]string{base, local})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Jobs["demo"].Command, "local"; got != want {
		t.Fatalf("demo command = %q, want %q", got, want)
	}
	if cfg.Jobs["demo"].Enabled {
		t.Fatal("the local job did not replace the base job as a whole")
	}
	if got, want := cfg.Jobs["demo"].Source, local; got != want {
		t.Fatalf("demo source = %q, want %q", got, want)
	}
	if got, want := cfg.Jobs["keep"].Source, base; got != want {
		t.Fatalf("keep source = %q, want %q", got, want)
	}
	if len(cfg.Paths) != 2 || cfg.Paths[0] != base || cfg.Paths[1] != local {
		t.Fatalf("paths = %v, want [%s %s]", cfg.Paths, base, local)
	}
}

func TestLoadAllKeepsEachFilesBaseDirectory(t *testing.T) {
	root := t.TempDir()
	one, two := filepath.Join(root, "one"), filepath.Join(root, "two")
	for _, dir := range []string{one, two} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	base := writeFile(t, one, "jobs.toml", "[jobs.a]\ncommand = \"true\"\n")
	local := writeFile(t, two, "jobs.local.toml", "[jobs.b]\ncommand = \"true\"\n")
	cfg, err := LoadAll([]string{base, local})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Jobs["a"].Cwd; got != one {
		t.Fatalf("job a cwd = %q, want %q", got, one)
	}
	if got := cfg.Jobs["b"].Cwd; got != two {
		t.Fatalf("job b cwd = %q, want %q", got, two)
	}
}

func TestLocate(t *testing.T) {
	dir := t.TempDir()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
	t.Setenv("JOBCTL_CONFIG", "")

	// macOS reports /private/var for a /var directory, so compare resolved paths.
	same := func(got, want string) bool {
		a, err := filepath.EvalSymlinks(got)
		if err != nil {
			return false
		}
		b, err := filepath.EvalSymlinks(want)
		return err == nil && a == b
	}

	main := writeFile(t, dir, "jobs.toml", "[jobs.a]\ncommand = \"true\"\n")
	paths, err := Locate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || !same(paths[0], main) {
		t.Fatalf("paths = %v, want [%s]", paths, main)
	}

	local := writeFile(t, dir, "jobs.local.toml", "[jobs.b]\ncommand = \"true\"\n")
	paths, err = Locate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || !same(paths[0], main) || !same(paths[1], local) {
		t.Fatalf("paths = %v, want [%s %s]", paths, main, local)
	}

	explicit, err := Locate([]string{"b.toml", "a.toml"})
	if err != nil {
		t.Fatal(err)
	}
	if len(explicit) != 2 || !strings.HasSuffix(explicit[0], "b.toml") || !strings.HasSuffix(explicit[1], "a.toml") {
		t.Fatalf("explicit paths = %v, want the given order and no implicit local file", explicit)
	}

	t.Setenv("JOBCTL_CONFIG", main)
	paths, err = Locate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || !same(paths[0], main) {
		t.Fatalf("paths = %v, want the environment's single file", paths)
	}
}

func TestValidateAllReportsEveryFile(t *testing.T) {
	dir := t.TempDir()
	good := writeFile(t, dir, "jobs.toml", "[jobs.a]\ncommand = \"true\"\n")
	bad := writeFile(t, dir, "jobs.local.toml", "[jobs.b]\nschedule = \"daily 25:00\"\n")
	err := ValidateAll([]string{good, bad})
	if err == nil {
		t.Fatal("an invalid second file was accepted")
	}
	if !strings.Contains(err.Error(), bad) || !strings.Contains(err.Error(), "command: required") {
		t.Fatalf("error = %v, want it to name %s", err, bad)
	}
	if strings.Contains(err.Error(), good+":") {
		t.Fatalf("error = %v, want it to leave %s alone", err, good)
	}
}
