package factory

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

func doctor(ctx context.Context, args []string, out io.Writer, runner Runner) error {
	// Reuse the parser's option handling; doctor has no positional arguments.
	_, err := factoryPositionals(args, 1)
	if err != nil && err.Error() != "See factory --help for the positional arguments." {
		return err
	}
	if len(args) != 0 && !(len(args) == 1 && args[0] == "--") {
		return errors.New("See factory --help for the positional arguments.")
	}
	service := Service{Runner: runner}
	if runner == nil {
		runner = commandRunner{}
	}
	commands := []struct {
		program string
		args    []string
	}{
		{"git", []string{"--version"}}, {"sbx", []string{"version"}},
		{"sbx", []string{"ls", "--format", "json"}},
		{"sbx", []string{"secret", "set-custom", "--help"}},
		{"sbx", []string{"env", "create", "--help"}},
	}
	for i, cmd := range commands {
		failure := cmd.program + " " + cmd.args[0] + " failed. Check ENROLLMENT.md for recovery."
		var data []byte
		if i == 2 {
			failure = "Sandbox inventory failed. Check the local daemon and its /v0 API in ENROLLMENT.md."
			data, err = service.listSandboxes(ctx, false)
		} else {
			data, err = runner.Run(ctx, cmd.program, cmd.args, ExecOptions{Failure: failure})
		}
		if err != nil {
			return errors.New(failure)
		}
		output := trimProbeOutput(decodeProbeOutput(data))
		if i < 2 {
			if err := writeOutput(out, output+"\n"); err != nil {
				return err
			}
		}
		if i == 2 && !json.Valid([]byte(output)) {
			return errors.New("Invalid JSON in sandbox inventory.")
		}
	}
	return writeOutput(out, "Local sandbox inventory, environment templates and custom credential command available.\n")
}

// Node String.prototype.trim uses ECMAScript whitespace and line terminators.
func trimProbeOutput(output string) string {
	return strings.TrimFunc(output, func(r rune) bool {
		switch r {
		case '\t', '\v', '\f', '\n', '\r', '\u2028', '\u2029', '\ufeff':
			return true
		default:
			return unicode.Is(unicode.Zs, r)
		}
	})
}

// Node replaces each malformed UTF-8 subsequence with a replacement character.
func decodeProbeOutput(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	var decoded strings.Builder
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		if r == utf8.RuneError && size == 1 {
			// Consume an incomplete valid prefix, leaving the next malformed
			// byte for the next iteration.
			for size < len(data) && !utf8.FullRune(data[:size+1]) {
				size++
			}
		}
		decoded.WriteRune(r)
		data = data[size:]
	}
	return decoded.String()
}
