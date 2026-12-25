// Internal adapter shared by the shell smoke test and GitHub binding script.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/mdelapenya/olympus/internal/sandboxinventory"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	err := run(ctx, os.Args[1:])
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Sandbox inventory or guest command failed. Check the running sandbox and its identity.")
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	boxes, err := sandboxinventory.List(ctx)
	if err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "list" {
		return json.NewEncoder(os.Stdout).Encode(boxes)
	}
	invalid := errors.New("invalid sandbox selection")
	if len(args) < 2 || args[1] == "" || args[1][0] == '-' {
		return invalid
	}
	name := args[1]
	var target sandboxinventory.Box
	for _, b := range boxes {
		if b.Name == name {
			if target.Name != "" {
				return invalid
			}
			target = b
		}
	}
	if target.ID == "" || target.Status != "running" {
		return invalid
	}
	if len(args) == 2 && args[0] == "id" {
		fmt.Println(target.ID)
		return nil
	}
	if len(args) < 4 || args[2] != target.ID {
		return invalid
	}
	var input io.Reader
	fallback := []string{"exec"}
	switch args[0] {
	case "stdin":
		input = os.Stdin
		fallback = append(fallback, "-i")
	case "exec":
	default:
		return invalid
	}
	err = sandboxinventory.Run(ctx, name, target.ID, args[3:], nil, input, os.Stdout, os.Stderr)
	if !errors.Is(err, sandboxinventory.ErrNoProcesses) {
		return err
	}
	if _, err := sandboxinventory.Target(ctx, name, target.ID); err != nil {
		return err
	}
	fallback = append(fallback, name, "--")
	cmd := exec.CommandContext(ctx, "sbx", append(fallback, args[3:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, os.Stdout, os.Stderr
	return cmd.Run()
}
