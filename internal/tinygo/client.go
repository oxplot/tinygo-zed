// Package tinygo reads target and port metadata from the TinyGo command-line
// interface. Commands are executed directly rather than through a shell, and
// command-derived names are constrained before they reach generated tasks.
package tinygo

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"
)

// Info is the subset of `tinygo info -json` required to configure gopls and
// decide whether a target supports flashing or needs a serial port.
type Info struct {
	// Target contains the flashing fields from TinyGo's resolved target spec.
	Target struct {
		// FlashMethod selects TinyGo's built-in flashing implementation.
		FlashMethod string `json:"flash-method"`
		// FlashCommand is a target-provided external flashing command template.
		FlashCommand string `json:"flash-command"`
		// PortReset records whether TinyGo performs a 1200-baud port reset.
		PortReset string `json:"flash-1200-bps-reset"`
	} `json:"target"`
	// GOROOT is TinyGo's generated Go root for this target and TinyGo version.
	GOROOT string `json:"goroot"`
	// GOOS and GOARCH select the target platform presented to Go tooling.
	GOOS   string `json:"goos"`
	GOARCH string `json:"goarch"`
	// GOARM and GOMIPS contain optional architecture tuning values.
	GOARM  string `json:"goarm"`
	GOMIPS string `json:"gomips"`
	// BuildTags are the complete target tags required for package discovery.
	BuildTags []string `json:"build_tags"`
}

// Port describes one device reported by `tinygo ports`.
type Port struct {
	// Name is the device path or COM port accepted by TinyGo's -port flag.
	Name string
	// ID is the hardware identifier reported by TinyGo.
	ID string
	// Boards is TinyGo's optional human-readable board match.
	Boards string
}

// Client runs a specific TinyGo executable from a project root. Target metadata
// is cached per client and may be queried concurrently.
type Client struct {
	executable string
	root       string

	mu        sync.Mutex
	infoCache map[string]Info
}

// New returns a client that invokes executable with root as its working
// directory. It does not verify either path until a command is run.
func New(executable, root string) *Client {
	return &Client{executable: executable, root: root, infoCache: make(map[string]Info)}
}

// Targets returns the sorted, unique target names reported by TinyGo. It rejects
// empty output and names that would be unsafe to place in generated task
// arguments.
func (c *Client) Targets(ctx context.Context) ([]string, error) {
	output, err := c.run(ctx, "targets")
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var targets []string
	for line := range strings.SplitSeq(string(output), "\n") {
		target := strings.TrimSpace(line)
		if target == "" {
			continue
		}
		if !validTargetName(target) {
			return nil, fmt.Errorf("`tinygo targets` returned unsafe target name %q", target)
		}
		if _, exists := seen[target]; exists {
			continue
		}
		seen[target] = struct{}{}
		targets = append(targets, target)
	}
	if len(targets) == 0 {
		return nil, errorsFor("tinygo targets", "returned no targets")
	}
	sort.Strings(targets)
	return targets, nil
}

// Info returns complete metadata for target. Successful results are cached, so
// callers must treat the returned Info as read-only; cancellation affects only
// cache misses that start a subprocess.
func (c *Client) Info(ctx context.Context, target string) (Info, error) {
	c.mu.Lock()
	info, ok := c.infoCache[target]
	c.mu.Unlock()
	if ok {
		return info, nil
	}

	output, err := c.run(ctx, "info", "-json", target)
	if err != nil {
		return Info{}, err
	}
	if err := json.Unmarshal(output, &info); err != nil {
		return Info{}, fmt.Errorf("decode `tinygo info -json %s`: %w", target, err)
	}
	if info.GOROOT == "" || info.GOOS == "" || info.GOARCH == "" || len(info.BuildTags) == 0 {
		return Info{}, errorsFor("tinygo info", "returned incomplete target metadata")
	}

	c.mu.Lock()
	c.infoCache[target] = info
	c.mu.Unlock()
	return info, nil
}

// Ports returns devices reported by TinyGo, sorted by port name. An empty list
// is valid; malformed or unsafe port names fail the entire query.
func (c *Client) Ports(ctx context.Context) ([]Port, error) {
	output, err := c.run(ctx, "ports")
	if err != nil {
		return nil, err
	}
	var ports []Port
	for line := range strings.SplitSeq(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] == "Port" || strings.HasPrefix(line, "No serial ports") {
			continue
		}
		if !validPortName(fields[0]) {
			return nil, fmt.Errorf("`tinygo ports` returned unsafe port name %q", fields[0])
		}
		port := Port{Name: fields[0], ID: fields[1]}
		if len(fields) > 2 {
			port.Boards = strings.Join(fields[2:], " ")
		}
		ports = append(ports, port)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i].Name < ports[j].Name })
	return ports, nil
}

// ValidateTarget requires target to be both syntactically safe and present in
// `tinygo targets`, then verifies that complete metadata can be loaded for it.
func (c *Client) ValidateTarget(ctx context.Context, target string) error {
	if !validTargetName(target) {
		return fmt.Errorf("unsafe TinyGo target name %q", target)
	}
	targets, err := c.Targets(ctx)
	if err != nil {
		return err
	}
	index := sort.SearchStrings(targets, target)
	if index == len(targets) || targets[index] != target {
		return fmt.Errorf("TinyGo target %q is not reported by `tinygo targets`", target)
	}
	_, err = c.Info(ctx, target)
	return err
}

// ValidatePort accepts an empty value for automatic port detection. Non-empty
// values are restricted to characters used by Unix device paths and Windows
// COM ports so generated task arguments cannot smuggle shell syntax.
func ValidatePort(port string) error {
	if port != "" && !validPortName(port) {
		return fmt.Errorf("unsafe TinyGo port name %q", port)
	}
	return nil
}

// PortRelevant reports whether flashing the target may require an explicit
// serial port. Mass-storage targets intentionally return false even if their
// metadata also advertises reset behavior.
func PortRelevant(info Info) bool {
	if !CanFlash(info) {
		return false
	}
	if info.Target.FlashMethod == "msd" {
		return false
	}
	return info.Target.PortReset == "true" ||
		strings.Contains(info.Target.FlashCommand, "{port}") ||
		strings.Contains(info.Target.FlashMethod, "esp32") ||
		strings.Contains(info.Target.FlashMethod, "serial") ||
		strings.Contains(info.Target.FlashMethod, "bossac")
}

// CanFlash reports whether TinyGo provides either a flash method or a custom
// flash command for the target.
func CanFlash(info Info) bool {
	return info.Target.FlashMethod != "" || info.Target.FlashCommand != ""
}

func (c *Client) run(ctx context.Context, arguments ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, c.executable, arguments...)
	command.Dir = c.root
	output, err := command.CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			message = err.Error()
		}
		return nil, fmt.Errorf("`tinygo %s` failed: %s", strings.Join(arguments, " "), message)
	}
	return output, nil
}

func errorsFor(command, message string) error {
	return fmt.Errorf("`%s` %s", command, message)
}

func validTargetName(target string) bool {
	if len(target) == 0 || len(target) > 128 {
		return false
	}
	for index, character := range target {
		if character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			index > 0 && strings.ContainsRune("._+-", character) {
			continue
		}
		return false
	}
	return true
}

func validPortName(port string) bool {
	if len(port) == 0 || len(port) > 512 {
		return false
	}
	for _, character := range port {
		if character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			strings.ContainsRune("_./:\\-", character) {
			continue
		}
		return false
	}
	return true
}
