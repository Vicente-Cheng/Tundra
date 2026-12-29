package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/Vicente-Cheng/Tundra/internal/fencehost"
	"github.com/Vicente-Cheng/Tundra/internal/fencing"
)

func hardware(ctx context.Context, dir *os.File, action string, op fencing.Operation) error {
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	script := "ci/safety/qemu.py"
	if os.Getenv("SCENARIO") == "standard" || os.Getenv("SCENARIO") == "controller" {
		script = "ci/safety/standard.py"
	}
	cmd := exec.CommandContext(ctx, "python3", "-Bu", script, action)
	// Keep the flock alive if the coordinator exits during a hardware call.
	cmd.ExtraFiles = []*os.File{dir}
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 42 {
		return fmt.Errorf("%w: unsupported recovery image", fencing.ErrDenied)
	}
	return err
}

func run() error {
	root := os.Getenv("TUNDRA_LAB")
	if os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || !filepath.IsAbs(root) || len(os.Args) != 2 {
		return errors.New("requires one operation in a disposable hosted lab")
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	lab := "e48"
	if os.Getenv("SCENARIO") == "standard" || os.Getenv("SCENARIO") == "controller" {
		lab = "e51"
	}
	namespace := ""
	if os.Getenv("SCENARIO") == "controller" {
		namespace = "tundra-system"
	}
	return fencehost.RunFixture(filepath.Join(root, lab), lab, namespace, os.Args[1], input, hardware)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, fencing.ErrConflict) || errors.Is(err, fencing.ErrDenied) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}
