package tools

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/taigrr/crush/internal/filepathext"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/fantasy"
	"github.com/taigrr/goat"
)

const (
	TLAToolName = "tla"

	tlaActionCheck    = "check"
	tlaActionValidate = "validate"
	tlaActionParse    = "parse"
	tlaActionConform  = "conform"

	tlaDefaultTimeout   = 60 * time.Second
	tlaMaxTimeout       = 600 * time.Second
	tlaDefaultMaxStates = 1_000_000
	tlaMaxMaxStates     = 20_000_000
	tlaMaxOutputBytes   = 24 * 1024
	tlaSpecExt          = ".tla"
	tlaConfigExt        = ".cfg"
)

//go:embed tla.md
var tlaDescription string

// TLAParams are the inputs of the tla tool. Specifications are always read
// from files so that the model and the user see the same text.
type TLAParams struct {
	Action         string `json:"action,omitempty" description:"check (default): model-check the spec; validate: parse and bind the config without checking; parse: list a module's constants, variables and definitions; conform: check a recorded trace against the spec"`
	Spec           string `json:"spec" description:"Path to the root module (.tla), relative to the working directory"`
	Config         string `json:"config,omitempty" description:"Path to the model configuration (.cfg); default: the spec path with .cfg"`
	Trace          string `json:"trace,omitempty" description:"conform only: path to the recorded trace (JSON Lines, or one JSON array, of {\"action\":..,\"state\":{..}} observations)"`
	NoDeadlock     bool   `json:"no_deadlock,omitempty" description:"Do not report deadlock (states without successors)"`
	MaxStates      int64  `json:"max_states,omitempty" description:"Stop after this many distinct states (default 1000000, max 20000000)"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" description:"Give up after this many seconds (default 60, max 600)"`
	Hidden         int    `json:"hidden,omitempty" description:"conform only: allow up to this many unlogged steps before each observation"`
	Stutter        bool   `json:"stutter,omitempty" description:"conform only: an observation without an action may be a snapshot of an unchanged state"`
}

// tlaSlots bounds how many checks run at once in this process. goat keeps
// all check state per call, so checks are independent; the bound only
// stops many parallel checks from exhausting CPU and memory. Callers beyond
// the bound wait for a slot rather than fail.
var tlaSlots = make(chan struct{}, max(4, runtime.NumCPU()))

// NewTLATool returns the tla tool, which runs the goat TLA+ model checker
// in-process. Specs run sandboxed: commands, file writes and environment
// variables are unavailable to them.
func NewTLATool(permissions permission.Service, workingDir WorkingDirFunc) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		TLAToolName,
		tlaDescription,
		func(ctx context.Context, params TLAParams, call fantasy.ToolCall) (resp fantasy.ToolResponse, retErr error) {
			// goat v0.0.1 can panic out of its API (GOAT-1); never let a
			// model take the whole Crush process down with it.
			defer func() {
				if r := recover(); r != nil {
					slog.Error("TLA+ model checker panicked", "spec", params.Spec, "panic", r)
					resp, retErr = fantasy.NewTextErrorResponse(fmt.Sprintf("model checker crashed: %v; nothing was proven", r)), nil
				}
			}()
			action := params.Action
			if action == "" {
				action = tlaActionCheck
			}
			switch action {
			case tlaActionCheck, tlaActionValidate, tlaActionParse, tlaActionConform:
			default:
				return fantasy.NewTextErrorResponse(fmt.Sprintf("unknown action %q: use check, validate, parse or conform", action)), nil
			}
			if strings.TrimSpace(params.Spec) == "" {
				return fantasy.NewTextErrorResponse("spec is required: the path of the root .tla module"), nil
			}

			wd := workingDir(ctx)
			paths := []string{tlaPath(wd, params.Spec, tlaSpecExt)}
			if params.Config != "" {
				paths = append(paths, tlaPath(wd, params.Config, tlaConfigExt))
			}
			if action == tlaActionConform {
				if params.Trace == "" {
					return fantasy.NewTextErrorResponse("trace is required for action conform"), nil
				}
				paths = append(paths, filepathext.SmartJoin(wd, params.Trace))
			}
			for _, p := range paths {
				if resp, ok := tlaAuthorize(ctx, permissions, call, wd, p); !ok {
					return resp, nil
				}
			}
			spec := paths[0]
			config := ""
			if params.Config != "" {
				config = paths[1]
			}

			switch action {
			case tlaActionParse:
				return tlaParse(spec)
			case tlaActionValidate:
				return tlaValidate(spec, config)
			}

			select {
			case tlaSlots <- struct{}{}:
			case <-ctx.Done():
				return fantasy.NewTextErrorResponse("cancelled while waiting for other TLA+ checks in this Crush process to finish"), nil
			}
			defer func() { <-tlaSlots }()

			timeout := tlaDefaultTimeout
			if params.TimeoutSeconds > 0 {
				timeout = min(time.Duration(params.TimeoutSeconds)*time.Second, tlaMaxTimeout)
			}
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			if action == tlaActionConform {
				return tlaConform(ctx, spec, config, paths[len(paths)-1], params)
			}
			return tlaCheck(ctx, spec, config, params, timeout)
		},
	)
}

func tlaPath(wd, p, ext string) string {
	full := filepathext.SmartJoin(wd, p)
	if filepath.Ext(full) == "" {
		full += ext
	}
	return full
}

// tlaAuthorize asks for permission to read a file outside the working
// directory, as the view tool does.
func tlaAuthorize(ctx context.Context, permissions permission.Service, call fantasy.ToolCall, wd, path string) (fantasy.ToolResponse, bool) {
	absWD, err := filepath.Abs(wd)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("error resolving working directory: %s", err)), false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("error resolving path: %s", err)), false
	}
	rel, err := filepath.Rel(absWD, absPath)
	if err == nil && !strings.HasPrefix(rel, "..") {
		return fantasy.ToolResponse{}, true
	}
	sessionID := GetSessionFromContext(ctx)
	if sessionID == "" {
		return fantasy.NewTextErrorResponse("session ID is required for reading files outside the working directory"), false
	}
	granted, err := permissions.Request(ctx, permission.CreatePermissionRequest{
		SessionID:   sessionID,
		Path:        absPath,
		ToolCallID:  call.ID,
		ToolName:    TLAToolName,
		Action:      "read",
		Description: fmt.Sprintf("Model-check a TLA+ file outside the working directory: %s", absPath),
	})
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), false
	}
	if !granted {
		return NewPermissionDeniedResponse(), false
	}
	return fantasy.ToolResponse{}, true
}

func tlaCheck(ctx context.Context, spec, config string, params TLAParams, timeout time.Duration) (fantasy.ToolResponse, error) {
	maxStates := int64(tlaDefaultMaxStates)
	if params.MaxStates > 0 {
		maxStates = min(params.MaxStates, tlaMaxMaxStates)
	}
	res, err := goat.Check(ctx, goat.Options{
		Spec:   spec,
		Config: config,
		// One worker per check: goat v0.0.1's parallel search can report a
		// violated temporal property as ok (GOAT-3), crash during periodic
		// liveness checks (GOAT-1) and overshoot max_states (GOAT-2).
		// Concurrency comes from running several checks at once instead.
		Workers:    1,
		NoDeadlock: params.NoDeadlock,
		Text:       true,
		Sandbox:    true,
		MaxStates:  maxStates,
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("the check did not finish within %s; make the model smaller (fewer processes, smaller constants, a state CONSTRAINT) or raise timeout_seconds", timeout)), nil
	}
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("model checker failed: %s", err)), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "status: %s", res.Status)
	if res.Name != "" {
		fmt.Fprintf(&sb, " (%s)", res.Name)
	}
	fmt.Fprintf(&sb, "\ndistinct states: %d, generated: %d, depth: %d\n", res.Distinct, res.Generated, res.Depth)
	switch res.Status {
	case goat.StatusOK:
		sb.WriteString("No violation in the model as configured. This holds only for these constants and bounds.\n")
	case goat.StatusStateLimit:
		fmt.Fprintf(&sb, "Stopped at %d distinct states before exploring the whole model: nothing was proven. Shrink the model or raise max_states.\n", maxStates)
	}
	sb.WriteString("\n")
	sb.WriteString(tlaTrim(res.Output))
	return fantasy.NewTextResponse(sb.String()), nil
}

func tlaValidate(spec, config string) (fantasy.ToolResponse, error) {
	module, err := os.ReadFile(spec)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	if config == "" {
		config = strings.TrimSuffix(spec, tlaSpecExt) + tlaConfigExt
	}
	cfg, err := os.ReadFile(config)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	modules, err := tlaSiblings(spec)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	v, err := goat.Validate(goat.Source{Module: string(module), Config: string(cfg), Modules: modules})
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	if !v.OK {
		return fantasy.NewTextResponse(fmt.Sprintf("invalid (%s error):\n%s", v.Kind, v.Message)), nil
	}
	var sb strings.Builder
	sb.WriteString("valid\n")
	fmt.Fprintf(&sb, "variables: %s\n", strings.Join(v.Variables, ", "))
	fmt.Fprintf(&sb, "actions: %s\n", strings.Join(v.Actions, ", "))
	fmt.Fprintf(&sb, "invariants: %s\n", strings.Join(v.Invariants, ", "))
	fmt.Fprintf(&sb, "properties: %s\n", strings.Join(v.Properties, ", "))
	return fantasy.NewTextResponse(sb.String()), nil
}

// tlaSiblings reads the other modules next to the spec, which it may extend
// or instantiate.
func tlaSiblings(spec string) (map[string]string, error) {
	entries, err := os.ReadDir(filepath.Dir(spec))
	if err != nil {
		return nil, err
	}
	modules := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || filepath.Ext(name) != tlaSpecExt || filepath.Join(filepath.Dir(spec), name) == spec {
			continue
		}
		text, err := os.ReadFile(filepath.Join(filepath.Dir(spec), name))
		if err != nil {
			return nil, err
		}
		modules[strings.TrimSuffix(name, tlaSpecExt)] = string(text)
	}
	return modules, nil
}

func tlaParse(spec string) (fantasy.ToolResponse, error) {
	module, err := os.ReadFile(spec)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	info, err := goat.Parse(string(module))
	var syntaxErr *goat.SyntaxError
	if errors.As(err, &syntaxErr) {
		return fantasy.NewTextResponse(fmt.Sprintf("syntax error at line %d, col %d: %s", syntaxErr.Line, syntaxErr.Col, syntaxErr.Message)), nil
	}
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "module %s\n", info.Name)
	if len(info.Extends) > 0 {
		fmt.Fprintf(&sb, "extends: %s\n", strings.Join(info.Extends, ", "))
	}
	fmt.Fprintf(&sb, "constants: %s\n", strings.Join(info.Constants, ", "))
	fmt.Fprintf(&sb, "variables: %s\n", strings.Join(info.Variables, ", "))
	for _, d := range info.Definitions {
		fmt.Fprintf(&sb, "  %s/%d (line %d)\n", d.Name, d.Arity, d.Line)
	}
	for _, i := range info.Instances {
		fmt.Fprintf(&sb, "  %s\n", i)
	}
	return fantasy.NewTextResponse(sb.String()), nil
}

func tlaConform(ctx context.Context, spec, config, tracePath string, params TLAParams) (fantasy.ToolResponse, error) {
	trace, err := os.ReadFile(tracePath)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	res, err := goat.Conform(ctx, goat.ConformOptions{
		Spec:    spec,
		Config:  config,
		Trace:   string(trace),
		Hidden:  params.Hidden,
		Stutter: params.Stutter,
		Text:    true,
		Sandbox: true,
	})
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("conformance check failed: %s", err)), nil
	}
	return fantasy.NewTextResponse(fmt.Sprintf("status: %s\n\n%s", res.Status, tlaTrim(res.Output))), nil
}

// tlaTrim keeps the head and the tail of long checker output; the
// counterexample's end (where the violation is) matters most.
func tlaTrim(out string) string {
	if len(out) <= tlaMaxOutputBytes {
		return out
	}
	head := tlaMaxOutputBytes / 4
	tail := tlaMaxOutputBytes - head
	return out[:head] + fmt.Sprintf("\n... [%d bytes omitted] ...\n", len(out)-head-tail) + out[len(out)-tail:]
}
