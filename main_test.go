package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oxplot/tinygo-zed/internal/project"
	tinygopkg "github.com/oxplot/tinygo-zed/internal/tinygo"
)

type fakeTinyGo struct {
	targets []string
	info    map[string]tinygopkg.Info
	ports   []tinygopkg.Port
}

func (fake *fakeTinyGo) Targets(context.Context) ([]string, error) {
	return append([]string(nil), fake.targets...), nil
}

func (fake *fakeTinyGo) Info(_ context.Context, target string) (tinygopkg.Info, error) {
	info, exists := fake.info[target]
	if !exists {
		return tinygopkg.Info{}, errors.New("unknown target " + target)
	}
	return info, nil
}

func (fake *fakeTinyGo) Ports(context.Context) ([]tinygopkg.Port, error) {
	return append([]tinygopkg.Port(nil), fake.ports...), nil
}

func (fake *fakeTinyGo) ValidateTarget(_ context.Context, target string) error {
	if _, exists := fake.info[target]; !exists {
		return errors.New("unknown target " + target)
	}
	return nil
}

func TestInitNonInteractiveCreatesProject(t *testing.T) {
	root := t.TempDir()
	output, _, err := runTestCLI(t, fakeClient(), false, "", "--root", root, "--no-input", "init", "--target", "pico")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "Initialized TinyGo project for pico") {
		t.Fatalf("unexpected output: %s", output)
	}
	if !strings.Contains(output, `click "Restricted Mode"`) || !strings.Contains(output, "ignores .zed/settings.json") {
		t.Fatalf("missing Zed trust guidance: %s", output)
	}
	config, err := project.LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if config.Target != "pico" {
		t.Fatalf("unexpected config: %#v", config)
	}
	assertContains(t, filepath.Join(root, ".zed", "settings.json"), `"GOARCH": "arm"`)
	assertContains(t, filepath.Join(root, ".zed", "tasks.json"), "TinyGo: Build (pico)")
	assertContains(t, filepath.Join(root, "go.mod"), "module "+filepath.Base(root))
}

func TestInitInteractiveSearchesTargets(t *testing.T) {
	root := t.TempDir()
	_, prompt, err := runTestCLI(t, fakeClient(), true, "pico\n", "--root", root, "init")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "Search TinyGo target") {
		t.Fatalf("target prompt was not shown: %s", prompt)
	}
	config, err := project.LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if config.Target != "pico" {
		t.Fatalf("unexpected config: %#v", config)
	}
}

func TestInitWithoutTargetFailsClosedWhenNonInteractive(t *testing.T) {
	root := t.TempDir()
	_, _, err := runTestCLI(t, fakeClient(), false, "", "--root", root, "--no-input", "init")
	if err == nil || !strings.Contains(err.Error(), "target is required") {
		t.Fatalf("expected target guidance, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".zed")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed init changed the project: %v", statErr)
	}
}

func TestTargetCommandRefreshesGoplsAndClearsIrrelevantPort(t *testing.T) {
	root := t.TempDir()
	client := fakeClient()
	_, _, err := runTestCLI(t, client, false, "", "--root", root, "--no-input", "init", "--target", "arduino-uno", "--port", "/dev/cu.usbmodem1")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = runTestCLI(t, client, false, "", "--root", root, "target", "wasm")
	if err != nil {
		t.Fatal(err)
	}
	config, err := project.LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if config.Target != "wasm" || config.Port != "" {
		t.Fatalf("unexpected config: %#v", config)
	}
	assertContains(t, filepath.Join(root, ".zed", "settings.json"), `"GOARCH": "wasm"`)
	contents, err := os.ReadFile(filepath.Join(root, ".zed", "tasks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "TinyGo: Flash") {
		t.Fatalf("non-flash target retained flash task:\n%s", contents)
	}
}

func TestPortCommandSupportsExplicitAndAutomaticPorts(t *testing.T) {
	root := t.TempDir()
	client := fakeClient()
	_, _, err := runTestCLI(t, client, false, "", "--root", root, "--no-input", "init", "--target", "arduino-uno", "--port", "auto")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = runTestCLI(t, client, false, "", "--root", root, "port", "/dev/cu.usbmodem1")
	if err != nil {
		t.Fatal(err)
	}
	assertContains(t, filepath.Join(root, ".zed", "tasks.json"), "-port=/dev/cu.usbmodem1")
	_, _, err = runTestCLI(t, client, false, "", "--root", root, "port", "auto")
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(root, ".zed", "tasks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "-port=") {
		t.Fatalf("automatic port left an explicit port:\n%s", contents)
	}
}

func TestDryRunDoesNotWrite(t *testing.T) {
	root := t.TempDir()
	output, _, err := runTestCLI(t, fakeClient(), false, "", "--root", root, "--dry-run", "--no-input", "init", "--target", "pico")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "dry run") || !strings.Contains(output, "create .zed/settings.json") {
		t.Fatalf("unexpected dry-run output: %s", output)
	}
	if strings.Contains(output, "Restricted Mode") {
		t.Fatalf("dry run incorrectly requested worktree trust: %s", output)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".zed")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dry run changed the project: %v", statErr)
	}
}

func TestBareCommandShowsHelp(t *testing.T) {
	output, _, err := runTestCLI(t, fakeClient(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "tinygo-zed init") || !strings.Contains(output, "COMMANDS:") {
		t.Fatalf("help is missing examples or commands:\n%s", output)
	}
}

func runTestCLI(t *testing.T, client tinyGoClient, interactive bool, input string, arguments ...string) (string, string, error) {
	t.Helper()
	var output bytes.Buffer
	var errorOutput bytes.Buffer
	app := &application{
		input:       strings.NewReader(input),
		output:      &output,
		errors:      &errorOutput,
		interactive: interactive,
		newClient: func(string) (tinyGoClient, error) {
			return client, nil
		},
	}
	args := append([]string{"tinygo-zed"}, arguments...)
	err := newCommand(app).Run(context.Background(), args)
	return output.String(), errorOutput.String(), err
}

func fakeClient() *fakeTinyGo {
	pico := tinygopkg.Info{GOROOT: "/tinygo/pico-goroot", GOOS: "linux", GOARCH: "arm", GOARM: "6", BuildTags: []string{"cortexm", "pico", "tinygo"}}
	pico.Target.FlashMethod = "msd"
	arduino := tinygopkg.Info{GOROOT: "/tinygo/arduino-goroot", GOOS: "linux", GOARCH: "avr", BuildTags: []string{"avr", "arduino", "tinygo"}}
	arduino.Target.FlashMethod = "serial"
	wasm := tinygopkg.Info{GOROOT: "/tinygo/wasm-goroot", GOOS: "js", GOARCH: "wasm", BuildTags: []string{"wasm", "tinygo"}}
	return &fakeTinyGo{
		targets: []string{"arduino-uno", "pico", "wasm"},
		info: map[string]tinygopkg.Info{
			"arduino-uno": arduino,
			"pico":        pico,
			"wasm":        wasm,
		},
		ports: []tinygopkg.Port{{Name: "/dev/cu.usbmodem1", ID: "2341:0043", Boards: "Arduino Uno"}},
	}
}

func assertContains(t *testing.T, path, expected string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), expected) {
		t.Fatalf("%s does not contain %q:\n%s", path, expected, contents)
	}
}
