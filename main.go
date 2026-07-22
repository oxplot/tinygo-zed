// Command tinygo-zed derives Zed's native gopls settings and project tasks
// from TinyGo's metadata for one target per repository.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/oxplot/tinygo-zed/internal/picker"
	"github.com/oxplot/tinygo-zed/internal/project"
	tinygopkg "github.com/oxplot/tinygo-zed/internal/tinygo"
	cli "github.com/urfave/cli/v3"
)

var version = "dev"

type tinyGoClient interface {
	Targets(context.Context) ([]string, error)
	Info(context.Context, string) (tinygopkg.Info, error)
	Ports(context.Context) ([]tinygopkg.Port, error)
	ValidateTarget(context.Context, string) error
}

type application struct {
	input       io.Reader
	output      io.Writer
	errors      io.Writer
	interactive bool
	newClient   func(string) (tinyGoClient, error)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app := &application{
		input:       os.Stdin,
		output:      os.Stdout,
		errors:      os.Stderr,
		interactive: isTerminal(os.Stdin),
		newClient:   newTinyGoClient,
	}
	if err := newCommand(app).Run(ctx, os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "tinygo-zed: %v\n", err)
		os.Exit(1)
	}
}

func newCommand(app *application) *cli.Command {
	return &cli.Command{
		Name:                  "tinygo-zed",
		Usage:                 "configure a Zed project for TinyGo",
		Version:               version,
		EnableShellCompletion: true,
		Suggest:               true,
		Reader:                app.input,
		Writer:                app.output,
		ErrWriter:             app.errors,
		UsageText: `tinygo-zed COMMAND [options]

Examples:
  tinygo-zed init
  tinygo-zed target pico
  tinygo-zed port /dev/cu.usbmodem1101
  tinygo-zed sync`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "root",
				Aliases: []string{"C"},
				Value:   ".",
				Usage:   "project directory",
			},
			&cli.BoolFlag{
				Name:  "no-input",
				Usage: "fail instead of prompting",
			},
			&cli.BoolFlag{
				Name:  "dry-run",
				Usage: "show changes without writing files",
			},
		},
		Commands: []*cli.Command{
			{
				Name:      "init",
				Usage:     "initialize a TinyGo project and its Zed configuration",
				UsageText: "tinygo-zed init [options]",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "target", Usage: "TinyGo target; prompts when omitted"},
					&cli.StringFlag{Name: "port", Usage: "flash port; use auto for automatic selection"},
				},
				Action: app.init,
			},
			{
				Name:      "target",
				Usage:     "change the project target",
				ArgsUsage: "[TARGET]",
				UsageText: "tinygo-zed target [options] [TARGET]",
				Action:    app.target,
			},
			{
				Name:      "port",
				Usage:     "change or clear the flash port",
				ArgsUsage: "[PORT|auto]",
				UsageText: "tinygo-zed port [options] [PORT|auto]",
				Action:    app.port,
			},
			{
				Name:      "sync",
				Usage:     "refresh Zed settings and tasks from TinyGo",
				UsageText: "tinygo-zed sync [options]",
				Action:    app.sync,
			},
		},
		Action: func(_ context.Context, command *cli.Command) error {
			return cli.ShowRootCommandHelp(command)
		},
	}
}

func (app *application) init(ctx context.Context, command *cli.Command) error {
	if command.NArg() != 0 {
		return errors.New("init accepts no positional arguments; use --target or --port")
	}
	root, client, err := app.projectClient(command)
	if err != nil {
		return err
	}
	initialized, err := project.Initialized(root)
	if err != nil {
		return err
	}
	if initialized {
		return fmt.Errorf("%s already exists; use `tinygo-zed target`, `port`, or `sync`", project.ConfigPath)
	}

	target := command.String("target")
	if target == "" {
		target, err = app.pickTarget(ctx, command, client)
		if err != nil {
			return err
		}
	}
	info, err := validatedInfo(ctx, client, target)
	if err != nil {
		return err
	}

	port := ""
	if command.IsSet("port") {
		port, err = normalizePort(command.String("port"))
		if err != nil {
			return err
		}
		if port != "" && !tinygopkg.PortRelevant(info) {
			return fmt.Errorf("TinyGo target %q does not use a flash port", target)
		}
	} else if tinygopkg.PortRelevant(info) && app.canPrompt(command) {
		selectedPort, pickErr := app.pickPort(ctx, client)
		if pickErr != nil {
			return pickErr
		}
		port, err = normalizePort(selectedPort)
		if err != nil {
			return err
		}
	}
	if err := tinygopkg.ValidatePort(port); err != nil {
		return err
	}

	config := project.Config{Target: target, Port: port}
	plan, err := project.PrepareInit(root, config, targetInfo(info))
	if err != nil {
		return err
	}
	if err := app.executePlan(command, plan, fmt.Sprintf("Initialized TinyGo project for %s", target)); err != nil {
		return err
	}
	if !command.Bool("dry-run") {
		fmt.Fprintln(app.output, `Next: open this directory in Zed, click "Restricted Mode" in the title bar, and trust the worktree.`)
		fmt.Fprintln(app.output, `Zed ignores .zed/settings.json until the worktree is trusted.`)
	}
	return nil
}

func (app *application) target(ctx context.Context, command *cli.Command) error {
	if command.NArg() > 1 {
		return errors.New("target accepts at most one target name")
	}
	root, client, err := app.projectClient(command)
	if err != nil {
		return err
	}
	config, err := project.LoadConfig(root)
	if err != nil {
		return err
	}

	target := command.Args().First()
	if target == "" {
		target, err = app.pickTarget(ctx, command, client)
		if err != nil {
			return err
		}
	}
	info, err := validatedInfo(ctx, client, target)
	if err != nil {
		return err
	}
	config.Target = target
	if !tinygopkg.PortRelevant(info) {
		config.Port = ""
	}
	if err := tinygopkg.ValidatePort(config.Port); err != nil {
		return err
	}

	plan, err := project.PrepareSync(root, config, targetInfo(info))
	if err != nil {
		return err
	}
	return app.executePlan(command, plan, fmt.Sprintf("Set TinyGo target to %s", target))
}

func (app *application) port(ctx context.Context, command *cli.Command) error {
	if command.NArg() > 1 {
		return errors.New("port accepts at most one port or `auto`")
	}
	root, client, err := app.projectClient(command)
	if err != nil {
		return err
	}
	config, err := project.LoadConfig(root)
	if err != nil {
		return err
	}
	info, err := validatedInfo(ctx, client, config.Target)
	if err != nil {
		return err
	}

	argument := command.Args().First()
	if !tinygopkg.PortRelevant(info) && !strings.EqualFold(argument, "auto") {
		return fmt.Errorf("TinyGo target %q does not use a flash port", config.Target)
	}
	if argument == "" {
		if !app.canPrompt(command) {
			return errors.New("port is required without an interactive terminal; pass a port or `auto`")
		}
		argument, err = app.pickPort(ctx, client)
		if err != nil {
			return err
		}
	}
	config.Port, err = normalizePort(argument)
	if err != nil {
		return err
	}
	if err := tinygopkg.ValidatePort(config.Port); err != nil {
		return err
	}

	plan, err := project.PrepareSync(root, config, targetInfo(info))
	if err != nil {
		return err
	}
	portDescription := config.Port
	if portDescription == "" {
		portDescription = "automatic"
	}
	return app.executePlan(command, plan, fmt.Sprintf("Set TinyGo flash port to %s", portDescription))
}

func (app *application) sync(ctx context.Context, command *cli.Command) error {
	if command.NArg() != 0 {
		return errors.New("sync accepts no arguments")
	}
	root, client, err := app.projectClient(command)
	if err != nil {
		return err
	}
	config, err := project.LoadConfig(root)
	if err != nil {
		return err
	}
	info, err := validatedInfo(ctx, client, config.Target)
	if err != nil {
		return err
	}
	if config.Port != "" && !tinygopkg.PortRelevant(info) {
		return fmt.Errorf("target %q does not use a flash port; run `tinygo-zed port auto`", config.Target)
	}
	if err := tinygopkg.ValidatePort(config.Port); err != nil {
		return err
	}
	plan, err := project.PrepareSync(root, config, targetInfo(info))
	if err != nil {
		return err
	}
	return app.executePlan(command, plan, fmt.Sprintf("Synchronized TinyGo project for %s", config.Target))
}

func (app *application) projectClient(command *cli.Command) (string, tinyGoClient, error) {
	root, err := project.ResolveRoot(command.String("root"))
	if err != nil {
		return "", nil, err
	}
	client, err := app.newClient(root)
	if err != nil {
		return "", nil, err
	}
	return root, client, nil
}

func (app *application) pickTarget(ctx context.Context, command *cli.Command, client tinyGoClient) (string, error) {
	if !app.canPrompt(command) {
		return "", errors.New("target is required without an interactive terminal; pass --target to init or a target to `tinygo-zed target`")
	}
	targets, err := client.Targets(ctx)
	if err != nil {
		return "", err
	}
	choices := make([]picker.Choice, 0, len(targets))
	for _, target := range targets {
		choices = append(choices, picker.Choice{Value: target})
	}
	return picker.Search(app.input, app.errors, "TinyGo target", choices)
}

func (app *application) pickPort(ctx context.Context, client tinyGoClient) (string, error) {
	ports, err := client.Ports(ctx)
	if err != nil {
		return "", err
	}
	choices := []picker.Choice{{Value: "auto", Description: "let TinyGo detect the port"}}
	for _, port := range ports {
		description := strings.TrimSpace(strings.Join([]string{port.ID, port.Boards}, " "))
		choices = append(choices, picker.Choice{Value: port.Name, Description: description})
	}
	selected, err := picker.Search(app.input, app.errors, "flash port", choices)
	if err != nil {
		return "", err
	}
	return selected, nil
}

func (app *application) canPrompt(command *cli.Command) bool {
	return app.interactive && !command.Bool("no-input")
}

func (app *application) executePlan(command *cli.Command, plan project.Plan, summary string) error {
	changes := plan.Changes()
	if len(changes) == 0 {
		fmt.Fprintln(app.output, summary+"; already up to date.")
		return nil
	}
	if command.Bool("dry-run") {
		fmt.Fprintln(app.output, summary+" (dry run):")
	} else {
		if err := plan.Apply(); err != nil {
			return err
		}
		fmt.Fprintln(app.output, summary+":")
	}
	for _, change := range changes {
		fmt.Fprintln(app.output, "  "+change)
	}
	return nil
}

func newTinyGoClient(root string) (tinyGoClient, error) {
	executable, err := exec.LookPath("tinygo")
	if err != nil {
		return nil, errors.New("TinyGo was not found on PATH; install TinyGo and retry")
	}
	return tinygopkg.New(executable, root), nil
}

func validatedInfo(ctx context.Context, client tinyGoClient, target string) (tinygopkg.Info, error) {
	if err := client.ValidateTarget(ctx, target); err != nil {
		return tinygopkg.Info{}, err
	}
	return client.Info(ctx, target)
}

func targetInfo(info tinygopkg.Info) project.TargetInfo {
	return project.TargetInfo{
		GOROOT:    info.GOROOT,
		GOOS:      info.GOOS,
		GOARCH:    info.GOARCH,
		GOARM:     info.GOARM,
		GOMIPS:    info.GOMIPS,
		BuildTags: append([]string(nil), info.BuildTags...),
		CanFlash:  tinygopkg.CanFlash(info),
	}
}

func normalizePort(port string) (string, error) {
	port = strings.TrimSpace(port)
	if strings.EqualFold(port, "auto") {
		return "", nil
	}
	if port == "" {
		return "", errors.New("port must not be empty; use `auto` to clear it")
	}
	return port, nil
}

func isTerminal(file *os.File) bool {
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
