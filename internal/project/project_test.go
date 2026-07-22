package project

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/tailscale/hujson"
)

func TestMergeSettingsConfiguresGoplsAndPreservesUserSettings(t *testing.T) {
	input := []byte(`{
  // This belongs to the user.
  "format_on_save": "on",
  "lsp": {
	"tinygo": { "settings": { "target": "old-target", "port": "" } },
    "gopls": {
      "settings": {
        "env": { "USER_SETTING": "kept", "GOARM": "stale" },
        "buildFlags": ["-mod=mod", "-tags=old,stale"]
      }
    }
  }
}`)

	merged, err := MergeSettings(input, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(merged), "This belongs to the user") {
		t.Fatal("existing comment was removed")
	}
	settings := standardObject(t, merged)
	if settings["format_on_save"] != "on" {
		t.Fatalf("unrelated setting changed: %#v", settings["format_on_save"])
	}
	gopls := settings["lsp"].(map[string]any)["gopls"].(map[string]any)["settings"].(map[string]any)["gopls"].(map[string]any)
	if _, exists := settings["lsp"].(map[string]any)["tinygo"]; exists {
		t.Fatal("obsolete extension language-server settings were preserved")
	}
	environment := gopls["env"].(map[string]any)
	for key, want := range map[string]string{
		"GOROOT":       "/cache/tinygo/goroot",
		"GOOS":         "linux",
		"GOARCH":       "arm",
		"GOARM":        "6",
		"USER_SETTING": "kept",
	} {
		if environment[key] != want {
			t.Fatalf("env[%q] = %#v, want %q", key, environment[key], want)
		}
	}
	flags := anyStrings(t, gopls["buildFlags"])
	if !slices.Equal(flags, []string{"-mod=mod", "-tags=cortexm,pico,tinygo"}) {
		t.Fatalf("unexpected build flags: %#v", flags)
	}
}

func TestMergeSettingsRemovesStaleArchitectureTuning(t *testing.T) {
	armSettings, err := MergeSettings(nil, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	wasm := TargetInfo{
		GOROOT: "/cache/tinygo/wasm-goroot", GOOS: "js", GOARCH: "wasm",
		BuildTags: []string{"wasm", "tinygo"},
	}
	merged, err := MergeSettings(armSettings, wasm)
	if err != nil {
		t.Fatal(err)
	}
	environment := standardObject(t, merged)["lsp"].(map[string]any)["gopls"].(map[string]any)["settings"].(map[string]any)["gopls"].(map[string]any)["env"].(map[string]any)
	if _, exists := environment["GOARM"]; exists {
		t.Fatalf("stale GOARM remains: %#v", environment)
	}
	if _, exists := environment["GOMIPS"]; exists {
		t.Fatalf("stale GOMIPS remains: %#v", environment)
	}
}

func TestMergeSettingsRejectsConflictingShape(t *testing.T) {
	_, err := MergeSettings([]byte(`{"lsp": []}`), picoInfo())
	if err == nil || !strings.Contains(err.Error(), "/lsp") {
		t.Fatalf("expected a precise shape error, got %v", err)
	}
}

func TestMergeSettingsKeepsCorrectGoplsSectionShape(t *testing.T) {
	input := []byte(`{
  "lsp": {
    "gopls": {
      "settings": {
        "gopls": {
          // This effective gopls option belongs to the user.
          "env": { "USER_SETTING": "kept" },
          "buildFlags": ["-mod=readonly"]
        }
      }
    }
  }
}`)

	merged, err := MergeSettings(input, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(merged), "This effective gopls option belongs to the user") {
		t.Fatal("existing nested comment was removed")
	}
	gopls := standardObject(t, merged)["lsp"].(map[string]any)["gopls"].(map[string]any)["settings"].(map[string]any)["gopls"].(map[string]any)
	if gopls["env"].(map[string]any)["USER_SETTING"] != "kept" {
		t.Fatalf("nested user environment was not preserved: %#v", gopls)
	}
	if got := anyStrings(t, gopls["buildFlags"]); !slices.Equal(got, []string{"-mod=readonly", "-tags=cortexm,pico,tinygo"}) {
		t.Fatalf("nested user build flags were not preserved: %#v", got)
	}
}

func TestMergeSettingsIsIdempotent(t *testing.T) {
	first, err := MergeSettings(nil, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	second, err := MergeSettings(first, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("settings merge changed stable input:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

func TestMergeTasksIsIdempotentAndKeepsUserTasks(t *testing.T) {
	input := []byte(`[
  // Keep this task and its comment.
  { "label": "User task", "command": "echo user" },
  {
    "label": "Old managed task",
    "command": "false",
    "env": { "ZED_TINYGO_MANAGED": "1" }
  }
]`)
	first, err := MergeTasks(input, "pico", "", true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := MergeTasks(first, "pico", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("managed task merge is not idempotent")
	}
	if !strings.Contains(string(first), "Keep this task") {
		t.Fatal("user task comment was removed")
	}

	var tasks []struct {
		Label string            `json:"label"`
		Env   map[string]string `json:"env"`
	}
	standard, err := hujson.Standardize(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(standard, &tasks); err != nil {
		t.Fatal(err)
	}
	managed := 0
	for _, task := range tasks {
		if task.Env[managedTaskEnvironmentVariable] == "1" {
			managed++
		}
	}
	if managed != 5 {
		t.Fatalf("got %d managed tasks, want 5", managed)
	}
	if tasks[0].Label != "User task" {
		t.Fatalf("user task was not preserved first: %#v", tasks)
	}
}

func TestMergeTasksOmitsFlashWhenTargetCannotFlash(t *testing.T) {
	tasks, err := MergeTasks(nil, "wasm", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(tasks), "TinyGo: Flash") {
		t.Fatal("flash task was generated for a target without a flash method")
	}
}

func TestPrepareInitAppliesCompleteProjectContract(t *testing.T) {
	root := t.TempDir()
	plan, err := PrepareInit(root, Config{Target: "pico"}, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	wantChanges := []string{
		"create .zed/tinygo.json",
		"create .zed/settings.json",
		"create .zed/tasks.json",
		"create go.mod",
		"create main.go",
	}
	if !slices.Equal(plan.Changes(), wantChanges) {
		t.Fatalf("changes = %#v, want %#v", plan.Changes(), wantChanges)
	}
	if err := plan.Apply(); err != nil {
		t.Fatal(err)
	}

	config, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if config.Target != "pico" || config.Port != "" {
		t.Fatalf("unexpected config: %#v", config)
	}
	assertFileContains(t, filepath.Join(root, ".zed", "settings.json"), `"GOROOT": "/cache/tinygo/goroot"`)
	assertFileContains(t, filepath.Join(root, ".zed", "tasks.json"), `"TinyGo: Flash (pico)"`)
	assertFileContains(t, filepath.Join(root, "go.mod"), "module "+filepath.Base(root))
	assertFileContains(t, filepath.Join(root, "main.go"), "func main() {}")

	resync, err := PrepareSync(root, config, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	if changes := resync.Changes(); len(changes) != 0 {
		t.Fatalf("stable project needs changes: %#v", changes)
	}
}

func TestPrepareSyncChangesConfigAndManagedTasks(t *testing.T) {
	root := t.TempDir()
	plan, err := PrepareInit(root, Config{Target: "pico"}, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(); err != nil {
		t.Fatal(err)
	}

	config := Config{Target: "arduino-uno", Port: "/dev/cu.usbmodem1"}
	info := picoInfo()
	plan, err = PrepareSync(root, config, info)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(); err != nil {
		t.Fatal(err)
	}
	assertFileContains(t, filepath.Join(root, ".zed", "tinygo.json"), `"target": "arduino-uno"`)
	assertFileContains(t, filepath.Join(root, ".zed", "tasks.json"), "TinyGo: Build (arduino-uno)")
	assertFileContains(t, filepath.Join(root, ".zed", "tasks.json"), "-port=/dev/cu.usbmodem1")
}

func TestPrepareInitRejectsSymlinkedZedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires additional privileges on Windows")
	}
	root := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".zed")); err != nil {
		t.Fatal(err)
	}
	_, err := PrepareInit(root, Config{Target: "pico"}, picoInfo())
	if err == nil || !strings.Contains(err.Error(), "symlinked .zed") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
}

func TestApplyRefusesConcurrentFileChanges(t *testing.T) {
	root := t.TempDir()
	plan, err := PrepareInit(root, Config{Target: "pico"}, picoInfo())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".zed"), 0o755); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(root, ".zed", "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"user":"new edit"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(); err == nil || !strings.Contains(err.Error(), "changed while") {
		t.Fatalf("expected concurrent-change refusal, got %v", err)
	}
	assertFileContains(t, settingsPath, `"new edit"`)
	if _, err := os.Stat(filepath.Join(root, ".zed", "tinygo.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed update partially applied config: %v", err)
	}
}

func TestLoadConfigRejectsUnknownFields(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".zed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".zed", "tinygo.json"), []byte(`{"target":"pico","typo":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig(root)
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown-field error, got %v", err)
	}
}

func TestDefaultModulePathIsSafeForGoImports(t *testing.T) {
	if got := defaultModulePath(filepath.Join("tmp", "Über Project")); got != "ber-project" {
		t.Fatalf("default module path = %q, want ber-project", got)
	}
}

func picoInfo() TargetInfo {
	return TargetInfo{
		GOROOT: "/cache/tinygo/goroot", GOOS: "linux", GOARCH: "arm", GOARM: "6",
		BuildTags: []string{"cortexm", "pico", "tinygo"}, CanFlash: true,
	}
}

func standardObject(t *testing.T, input []byte) map[string]any {
	t.Helper()
	standard, err := hujson.Standardize(input)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(standard, &object); err != nil {
		t.Fatal(err)
	}
	return object
}

func anyStrings(t *testing.T, value any) []string {
	t.Helper()
	values, ok := value.([]any)
	if !ok {
		t.Fatalf("value is not an array: %#v", value)
	}
	result := make([]string, len(values))
	for index, value := range values {
		result[index], ok = value.(string)
		if !ok {
			t.Fatalf("value at %d is not a string: %#v", index, value)
		}
	}
	return result
}

func assertFileContains(t *testing.T, path, expected string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), expected) {
		t.Fatalf("%s does not contain %q:\n%s", path, expected, contents)
	}
}
