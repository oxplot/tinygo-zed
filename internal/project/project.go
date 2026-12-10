// Package project owns the on-disk contract generated for a TinyGo Zed
// project. It merges managed values into user files, preserves unrelated HuJSON
// content, and rejects symlinks or concurrent edits before replacement.
package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/tailscale/hujson"
)

const (
	// ConfigPath is the project-relative source of truth for the selected target
	// and optional flash port.
	ConfigPath                     = ".zed/tinygo.json"
	managedTaskEnvironmentVariable = "ZED_TINYGO_MANAGED"
)

// Config contains the user-selected state from which Zed settings and tasks are
// derived. An empty Port delegates port discovery to TinyGo.
type Config struct {
	// Target is one exact name reported by `tinygo targets`.
	Target string `json:"target"`
	// Port is empty when TinyGo should discover the flash port automatically.
	Port string `json:"port,omitempty"`
}

// TargetInfo contains the validated TinyGo metadata needed to derive Zed
// configuration. BuildTags must contain at least one safe tag.
type TargetInfo struct {
	// GOROOT is TinyGo's generated Go root for the selected target and version.
	GOROOT string
	// GOOS and GOARCH select the target platform presented to gopls.
	GOOS   string
	GOARCH string
	// GOARM and GOMIPS are optional architecture tuning values.
	GOARM  string
	GOMIPS string
	// BuildTags is the complete tag set required for target package discovery.
	BuildTags []string
	// CanFlash controls whether the managed task set includes a flash task.
	CanFlash bool
}

// Plan is a prepared set of file replacements. Preparation captures the prior
// contents so Apply can refuse to overwrite intervening edits.
type Plan struct {
	root  string
	files []plannedFile
}

type plannedFile struct {
	path     string
	relative string
	contents []byte
	previous []byte
	existed  bool
	mode     os.FileMode
}

// ResolveRoot returns an absolute project directory after rejecting missing,
// non-directory, or symlinked roots and unsafe existing .zed paths.
func ResolveRoot(root string) (string, error) {
	return validateRoot(root)
}

// Initialized reports whether the project source-of-truth configuration exists.
// It applies the same root and file safety checks used by write operations.
func Initialized(root string) (bool, error) {
	root, err := validateRoot(root)
	if err != nil {
		return false, err
	}
	_, exists, _, err := readRegularFile(filepath.Join(root, filepath.FromSlash(ConfigPath)))
	return exists, err
}

// LoadConfig reads ConfigPath using strict JSON decoding. Unknown fields,
// trailing values, and an empty target are rejected rather than ignored.
func LoadConfig(root string) (Config, error) {
	root, err := validateRoot(root)
	if err != nil {
		return Config{}, err
	}
	contents, exists, _, err := readRegularFile(filepath.Join(root, filepath.FromSlash(ConfigPath)))
	if err != nil {
		return Config{}, err
	}
	if !exists {
		return Config{}, fmt.Errorf("%s is missing; run `tinygo-zed init` first", ConfigPath)
	}
	var config Config
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("read %s: %w", ConfigPath, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return Config{}, fmt.Errorf("read %s: %w", ConfigPath, err)
	}
	if config.Target == "" {
		return Config{}, fmt.Errorf("read %s: target must not be empty", ConfigPath)
	}
	return config, nil
}

// PrepareInit builds a plan for a previously unconfigured project. It creates
// managed Zed files and adds a minimal go.mod or main.go only when absent (or,
// for main.go, empty); it does not write until Plan.Apply is called.
func PrepareInit(root string, config Config, info TargetInfo) (Plan, error) {
	root, err := validateRoot(root)
	if err != nil {
		return Plan{}, err
	}
	if err := validateConfiguration(config, info); err != nil {
		return Plan{}, err
	}
	_, configExists, _, err := readRegularFile(filepath.Join(root, filepath.FromSlash(ConfigPath)))
	if err != nil {
		return Plan{}, err
	}
	if configExists {
		return Plan{}, fmt.Errorf("%s already exists; use `tinygo-zed target`, `port`, or `sync`", ConfigPath)
	}

	plan, err := prepareManagedFiles(root, config, info)
	if err != nil {
		return Plan{}, err
	}

	goModPath := filepath.Join(root, "go.mod")
	_, goModExists, _, err := readRegularFile(goModPath)
	if err != nil {
		return Plan{}, err
	}
	if !goModExists {
		modulePath := defaultModulePath(root)
		if err := plan.add("go.mod", fmt.Appendf(nil, "module %s\n\ngo %s\n", modulePath, goDirective())); err != nil {
			return Plan{}, err
		}
	}

	mainPath := filepath.Join(root, "main.go")
	mainContents, mainExists, _, err := readRegularFile(mainPath)
	if err != nil {
		return Plan{}, err
	}
	if !mainExists || len(bytes.TrimSpace(mainContents)) == 0 {
		if err := plan.add("main.go", []byte("package main\n\nfunc main() {}\n")); err != nil {
			return Plan{}, err
		}
	}

	return plan, nil
}

// PrepareSync builds a plan that reconciles managed Zed files with config and
// info. The project must already contain ConfigPath; unrelated settings and
// tasks are retained.
func PrepareSync(root string, config Config, info TargetInfo) (Plan, error) {
	root, err := validateRoot(root)
	if err != nil {
		return Plan{}, err
	}
	if err := validateConfiguration(config, info); err != nil {
		return Plan{}, err
	}
	_, configExists, _, err := readRegularFile(filepath.Join(root, filepath.FromSlash(ConfigPath)))
	if err != nil {
		return Plan{}, err
	}
	if !configExists {
		return Plan{}, fmt.Errorf("%s is missing; run `tinygo-zed init` first", ConfigPath)
	}
	return prepareManagedFiles(root, config, info)
}

// Changes returns human-readable create or update descriptions in application
// order. An empty result means the project is already synchronized.
func (plan Plan) Changes() []string {
	changes := make([]string, 0, len(plan.files))
	for _, file := range plan.files {
		verb := "update"
		if !file.existed {
			verb = "create"
		}
		changes = append(changes, verb+" "+file.relative)
	}
	return changes
}

// Apply stages every changed file before replacing any of them and refuses to
// proceed if a captured file changed after preparation. A non-empty Plan is
// single-use. Individual replacements are atomic, but the plan is not a
// filesystem transaction: ConfigPath is replaced first so rerunning PrepareSync
// repairs an interrupted application.
func (plan Plan) Apply() error {
	if len(plan.files) == 0 {
		return nil
	}
	if _, err := validateRoot(plan.root); err != nil {
		return err
	}
	zedDirectory := filepath.Join(plan.root, ".zed")
	if err := ensureDirectory(zedDirectory); err != nil {
		return err
	}

	type stagedFile struct {
		plannedFile
		temporary string
	}
	staged := make([]stagedFile, 0, len(plan.files))
	defer func() {
		for _, file := range staged {
			_ = os.Remove(file.temporary)
		}
	}()

	for _, file := range plan.files {
		current, exists, _, err := readRegularFile(file.path)
		if err != nil {
			return err
		}
		if exists != file.existed || !bytes.Equal(current, file.previous) {
			return fmt.Errorf("%s changed while the update was being prepared; rerun the command", file.relative)
		}
		temporary, err := os.CreateTemp(filepath.Dir(file.path), "."+filepath.Base(file.path)+".tmp-")
		if err != nil {
			return fmt.Errorf("stage %s: %w", file.relative, err)
		}
		staged = append(staged, stagedFile{plannedFile: file, temporary: temporary.Name()})
		if err := temporary.Chmod(file.mode); err != nil {
			temporary.Close()
			return fmt.Errorf("set permissions on staged %s: %w", file.relative, err)
		}
		if _, err := temporary.Write(file.contents); err != nil {
			temporary.Close()
			return fmt.Errorf("stage %s: %w", file.relative, err)
		}
		if err := temporary.Sync(); err != nil {
			temporary.Close()
			return fmt.Errorf("sync staged %s: %w", file.relative, err)
		}
		if err := temporary.Close(); err != nil {
			return fmt.Errorf("close staged %s: %w", file.relative, err)
		}
	}

	// The source-of-truth config is intentionally renamed first. If the process
	// is interrupted between renames, `tinygo-zed sync` deterministically repairs
	// the remaining derived files.
	for _, file := range staged {
		if err := os.Rename(file.temporary, file.path); err != nil {
			return fmt.Errorf("replace %s: %w", file.relative, err)
		}
		file.temporary = ""
	}
	return nil
}

func prepareManagedFiles(root string, config Config, info TargetInfo) (Plan, error) {
	plan := Plan{root: root}
	configContents, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return Plan{}, err
	}
	if err := plan.add(ConfigPath, withTrailingNewline(configContents)); err != nil {
		return Plan{}, err
	}

	settingsPath := filepath.Join(root, ".zed", "settings.json")
	settingsContents, _, _, err := readRegularFile(settingsPath)
	if err != nil {
		return Plan{}, err
	}
	mergedSettings, err := MergeSettings(settingsContents, info)
	if err != nil {
		return Plan{}, fmt.Errorf("merge .zed/settings.json: %w", err)
	}
	if err := plan.add(".zed/settings.json", mergedSettings); err != nil {
		return Plan{}, err
	}

	tasksPath := filepath.Join(root, ".zed", "tasks.json")
	tasksContents, _, _, err := readRegularFile(tasksPath)
	if err != nil {
		return Plan{}, err
	}
	mergedTasks, err := MergeTasks(tasksContents, config.Target, config.Port, info.CanFlash)
	if err != nil {
		return Plan{}, fmt.Errorf("merge .zed/tasks.json: %w", err)
	}
	if err := plan.add(".zed/tasks.json", mergedTasks); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

func (plan *Plan) add(relative string, contents []byte) error {
	path := filepath.Join(plan.root, filepath.FromSlash(relative))
	oldContents, exists, mode, err := readRegularFile(path)
	if err != nil {
		return err
	}
	if bytes.Equal(oldContents, contents) {
		return nil
	}
	if !exists {
		mode = 0o644
	}
	plan.files = append(plan.files, plannedFile{
		path:     path,
		relative: relative,
		contents: append([]byte(nil), contents...),
		previous: append([]byte(nil), oldContents...),
		existed:  exists,
		mode:     mode,
	})
	return nil
}

// MergeSettings returns Zed settings with TinyGo's target environment and build
// tags under the configuration section requested by gopls. It preserves HuJSON
// comments, unrelated settings, user environment entries, and non-tag build
// flags, and migrates the flat shape emitted by early CLI versions. It does not
// mutate input.
func MergeSettings(input []byte, info TargetInfo) ([]byte, error) {
	if err := validateTargetInfo(info); err != nil {
		return nil, err
	}
	managedEnvironment := goplsEnvironment(info)
	if len(input) == 0 {
		settings, err := json.MarshalIndent(map[string]any{
			"lsp": map[string]any{
				"gopls": map[string]any{
					"settings": map[string]any{
						"gopls": map[string]any{
							"env":        managedEnvironment,
							"buildFlags": []string{"-tags=" + strings.Join(info.BuildTags, ",")},
						},
					},
				},
			},
		}, "", "  ")
		if err != nil {
			return nil, err
		}
		return withTrailingNewline(settings), nil
	}
	value, err := hujson.Parse(input)
	if err != nil {
		return nil, err
	}
	if _, ok := value.Value.(*hujson.Object); !ok {
		return nil, errors.New("settings root must be an object")
	}

	if err := ensureObject(&value, "/lsp"); err != nil {
		return nil, err
	}
	// CLI-only releases supersede the language-server block written by the
	// original extension implementation.
	if err := removeJSONPointer(&value, "/lsp/tinygo"); err != nil {
		return nil, err
	}
	for _, pointer := range []string{
		"/lsp/gopls",
		"/lsp/gopls/settings",
	} {
		if err := ensureObject(&value, pointer); err != nil {
			return nil, err
		}
	}
	if err := migrateGoplsSettings(&value); err != nil {
		return nil, err
	}
	for _, pointer := range []string{
		"/lsp/gopls/settings/gopls",
		"/lsp/gopls/settings/gopls/env",
	} {
		if err := ensureObject(&value, pointer); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"GOROOT", "GOOS", "GOARCH", "GOARM", "GOMIPS"} {
		setting, exists := managedEnvironment[name]
		if !exists {
			continue
		}
		if err := setJSONPointer(&value, "/lsp/gopls/settings/gopls/env/"+name, setting); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"GOARM", "GOMIPS"} {
		if _, exists := managedEnvironment[name]; !exists {
			if err := removeJSONPointer(&value, "/lsp/gopls/settings/gopls/env/"+name); err != nil {
				return nil, err
			}
		}
	}

	buildFlags, err := existingBuildFlags(&value)
	if err != nil {
		return nil, err
	}
	managedBuildFlags := withoutTagFlags(buildFlags)
	managedBuildFlags = append(managedBuildFlags, "-tags="+strings.Join(info.BuildTags, ","))
	if !slices.Equal(buildFlags, managedBuildFlags) {
		if err := setJSONPointer(&value, "/lsp/gopls/settings/gopls/buildFlags", managedBuildFlags); err != nil {
			return nil, err
		}
	}

	return withTrailingNewline(value.Pack()), nil
}

func goplsEnvironment(info TargetInfo) map[string]string {
	environment := map[string]string{
		"GOROOT":      info.GOROOT,
		"GOOS":        info.GOOS,
		"GOARCH":      info.GOARCH,
		"CGO_ENABLED": "1",
	}
	if info.GOARCH == "arm" && info.GOARM != "" {
		environment["GOARM"] = info.GOARM
	}
	if (info.GOARCH == "mips" || info.GOARCH == "mipsle") && info.GOMIPS != "" {
		environment["GOMIPS"] = info.GOMIPS
	}
	return environment
}

// MergeTasks replaces only tasks marked as managed by tinygo-zed. User tasks
// and their HuJSON comments retain their relative order; the flash task is
// omitted when canFlash is false. It does not mutate input.
func MergeTasks(input []byte, target, port string, canFlash bool) ([]byte, error) {
	if target == "" {
		return nil, errors.New("target must not be empty")
	}
	if len(input) == 0 {
		input = []byte("[]")
	}
	value, err := hujson.Parse(input)
	if err != nil {
		return nil, err
	}
	array, ok := value.Value.(*hujson.Array)
	if !ok {
		return nil, errors.New("tasks root must be an array")
	}

	kept := array.Elements[:0]
	for _, element := range array.Elements {
		if !isManagedTask(element) {
			kept = append(kept, element)
		}
	}
	array.Elements = kept

	generatedTasks, err := renderTasks(target, port, canFlash)
	if err != nil {
		return nil, err
	}
	generated, err := hujson.Parse(generatedTasks)
	if err != nil {
		return nil, fmt.Errorf("parse built-in tasks: %w", err)
	}
	array.Elements = append(array.Elements, generated.Value.(*hujson.Array).Elements...)
	value.Format()
	return withTrailingNewline(value.Pack()), nil
}

func validateRoot(root string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve project root: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", fmt.Errorf("inspect project root: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("project root must be a directory, not a symlink")
	}
	zedDirectory := filepath.Join(root, ".zed")
	info, err = os.Lstat(zedDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return root, nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect .zed directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("refusing to manage project files through a non-directory or symlinked .zed path")
	}
	return root, nil
}

func ensureDirectory(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(path, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", path, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("refusing to write through non-directory or symlinked path %s", path)
	}
	return nil
}

func readRegularFile(path string) ([]byte, bool, os.FileMode, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, 0, nil
	}
	if err != nil {
		return nil, false, 0, fmt.Errorf("inspect %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false, 0, fmt.Errorf("refusing to replace non-regular or symlinked file %s", path)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, false, 0, fmt.Errorf("read %s: %w", path, err)
	}
	return contents, true, info.Mode().Perm(), nil
}

func validateConfiguration(config Config, info TargetInfo) error {
	if config.Target == "" {
		return errors.New("target must not be empty")
	}
	return validateTargetInfo(info)
}

func validateTargetInfo(info TargetInfo) error {
	if info.GOROOT == "" || info.GOOS == "" || info.GOARCH == "" || len(info.BuildTags) == 0 {
		return errors.New("TinyGo target metadata is incomplete")
	}
	for _, tag := range info.BuildTags {
		if tag == "" || strings.ContainsAny(tag, " \t\r\n,") {
			return fmt.Errorf("TinyGo returned unsafe build tag %q", tag)
		}
	}
	return nil
}

func ensureObject(value *hujson.Value, pointer string) error {
	if existing := value.Find(pointer); existing != nil {
		if _, ok := existing.Value.(*hujson.Object); !ok {
			return fmt.Errorf("settings value at %s must be an object", pointer)
		}
		return nil
	}
	return setJSONPointer(value, pointer, map[string]any{})
}

// migrateGoplsSettings repairs the flat shape emitted by early CLI versions.
// Zed selects the section requested by the server from this object, and gopls
// requests the "gopls" section, so its options must be nested under that key.
func migrateGoplsSettings(value *hujson.Value) error {
	const settingsPointer = "/lsp/gopls/settings"
	settings := value.Find(settingsPointer)
	if settings == nil {
		return fmt.Errorf("settings value at %s is missing", settingsPointer)
	}
	if _, ok := settings.Value.(*hujson.Object); !ok {
		return fmt.Errorf("settings value at %s must be an object", settingsPointer)
	}

	const sectionPointer = settingsPointer + "/gopls"
	if section := value.Find(sectionPointer); section != nil {
		if _, ok := section.Value.(*hujson.Object); !ok {
			return fmt.Errorf("settings value at %s must be an object", sectionPointer)
		}
		return nil
	}

	previous := settings.Clone()
	wrapper, err := hujson.Parse([]byte(`{"gopls": {}}`))
	if err != nil {
		return err
	}
	wrapperObject := wrapper.Value.(*hujson.Object)
	wrapperObject.Members[0].Value.Value = previous.Value
	settings.Value = wrapperObject
	return nil
}

func setJSONPointer(value *hujson.Value, pointer string, replacement any) error {
	patch, err := json.Marshal([]map[string]any{{
		"op":    "add",
		"path":  pointer,
		"value": replacement,
	}})
	if err != nil {
		return err
	}
	return value.Patch(patch)
}

func removeJSONPointer(value *hujson.Value, pointer string) error {
	if value.Find(pointer) == nil {
		return nil
	}
	patch, err := json.Marshal([]map[string]any{{"op": "remove", "path": pointer}})
	if err != nil {
		return err
	}
	return value.Patch(patch)
}

func existingBuildFlags(value *hujson.Value) ([]string, error) {
	const pointer = "/lsp/gopls/settings/gopls/buildFlags"
	existing := value.Find(pointer)
	if existing == nil {
		return nil, nil
	}
	copy := existing.Clone()
	copy.Standardize()
	var flags []string
	if err := json.Unmarshal(copy.Pack(), &flags); err != nil {
		return nil, fmt.Errorf("settings value at %s must be an array of strings", pointer)
	}
	return flags, nil
}

func withoutTagFlags(flags []string) []string {
	result := make([]string, 0, len(flags))
	for index := 0; index < len(flags); index++ {
		flag := flags[index]
		if flag == "-tags" || flag == "--tags" {
			index++
			continue
		}
		if strings.HasPrefix(flag, "-tags=") || strings.HasPrefix(flag, "--tags=") {
			continue
		}
		result = append(result, flag)
	}
	return result
}

func isManagedTask(value hujson.Value) bool {
	copy := value.Clone()
	copy.Standardize()
	var task struct {
		Env map[string]string `json:"env"`
	}
	if json.Unmarshal(copy.Pack(), &task) != nil {
		return false
	}
	return task.Env[managedTaskEnvironmentVariable] == "1"
}

func defaultModulePath(root string) string {
	name := strings.ToLower(filepath.Base(root))
	var result strings.Builder
	for _, character := range name {
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || strings.ContainsRune("-._~", character) {
			result.WriteRune(character)
		} else {
			result.WriteByte('-')
		}
	}
	module := strings.Trim(result.String(), "-.")
	if module == "" {
		return "tinygo-project"
	}
	return module
}

func goDirective() string {
	version := strings.TrimPrefix(runtime.Version(), "go")
	parts := strings.Split(version, ".")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "1.26.0"
	}
	return parts[0] + "." + parts[1] + ".0"
}

func withTrailingNewline(input []byte) []byte {
	return append([]byte(strings.TrimRight(string(input), "\r\n")), '\n')
}

type taskDefinition struct {
	Label   string            `json:"label"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	CWD     string            `json:"cwd"`
	Env     map[string]string `json:"env"`
	Save    string            `json:"save"`
}

func renderTasks(target, port string, canFlash bool) ([]byte, error) {
	managedEnvironment := map[string]string{managedTaskEnvironmentVariable: "1"}
	targetArgument := "-target=" + target
	flashArguments := []string{"flash", targetArgument}
	if port != "" {
		flashArguments = append(flashArguments, "-port="+port)
	}
	flashArguments = append(flashArguments, ".")
	withTarget := func(name string) string { return fmt.Sprintf("TinyGo: %s (%s)", name, target) }
	tasks := []taskDefinition{
		{Label: withTarget("Build"), Command: "tinygo", Args: []string{"build", targetArgument, "."}, CWD: "$ZED_WORKTREE_ROOT", Env: managedEnvironment, Save: "all"},
		{Label: "TinyGo: Test", Command: "tinygo", Args: []string{"test", "./..."}, CWD: "$ZED_WORKTREE_ROOT", Env: managedEnvironment, Save: "all"},
		{Label: withTarget("Size report"), Command: "tinygo", Args: []string{"build", targetArgument, "-size=short", "."}, CWD: "$ZED_WORKTREE_ROOT", Env: managedEnvironment, Save: "all"},
		{Label: withTarget("Allocation report"), Command: "tinygo", Args: []string{"build", targetArgument, "-print-allocs=.*", "."}, CWD: "$ZED_WORKTREE_ROOT", Env: managedEnvironment, Save: "all"},
	}
	if canFlash {
		tasks = append(tasks, taskDefinition{Label: withTarget("Flash"), Command: "tinygo", Args: flashArguments, CWD: "$ZED_WORKTREE_ROOT", Env: managedEnvironment, Save: "all"})
	}
	return json.MarshalIndent(tasks, "", "  ")
}
