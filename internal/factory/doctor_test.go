package factory

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
)

func TestDoctorProbes(t *testing.T) {
	commands := [][]string{{"git", "--version"}, {"sbx", "version"}, {"sbx", "ls", "--format", "json"}, {"sbx", "secret", "set-custom", "--help"}, {"sbx", "env", "create", "--help"}}
	for fail := -1; fail < len(commands); fail++ {
		t.Run(string(rune('a'+fail+1)), func(t *testing.T) {
			calls := 0
			deps := Deps{Runner: RunnerFunc(func(_ context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
				if calls >= len(commands) || !reflect.DeepEqual(append([]string{program}, args...), commands[calls]) {
					t.Fatalf("unexpected probe %s %q", program, args)
				}
				if options.Inherit || options.Failure == "" {
					t.Fatalf("unsafe options: %+v", options)
				}
				i := calls
				calls++
				if i == fail {
					return nil, errors.New("secret child output")
				}
				switch i {
				case 0:
					return []byte("\ufeffgit version 1\xff\xff\xe2\x82\n"), nil
				case 1:
					return []byte("\u2002sbx 2\u0085\ufeff"), nil
				case 2:
					return []byte("\ufeff[]\ufeff"), nil
				}
				return nil, nil
			})}
			out := ""
			if fail != 0 {
				out += "git version 1���\n"
			}
			if fail != 0 && fail != 1 {
				out += "sbx 2\u0085\n"
			}
			if fail < 0 {
				runCLI(t, deps, []string{"doctor", "--"}, 0, out+"Local sandbox inventory, environment templates and custom credential command available.\n", "")
				if calls != 5 {
					t.Fatal(calls)
				}
				return
			}
			want := commands[fail][0] + " " + commands[fail][1] + " failed. Check ENROLLMENT.md for recovery."
			if fail == 2 {
				want = "Sandbox inventory failed. Check the local daemon and its /v0 API in ENROLLMENT.md."
			}
			runCLI(t, deps, []string{"doctor"}, 1, out, "factory: "+want+"\n")
			if calls != fail+1 {
				t.Fatal(calls)
			}
		})
	}
}

func TestDoctorRejectsInputAndMalformedInventory(t *testing.T) {
	calls := 0
	deps := Deps{Runner: RunnerFunc(func(_ context.Context, _ string, _ []string, _ ExecOptions) ([]byte, error) {
		calls++
		if calls == 3 {
			return []byte("private invalid JSON"), nil
		}
		return []byte("version"), nil
	})}
	runCLI(t, deps, []string{"doctor", "extra"}, 1, "", "factory: See factory --help for the positional arguments.\n")
	runCLI(t, deps, []string{"doctor", "--", "--"}, 1, "", "factory: See factory --help for the positional arguments.\n")
	runCLI(t, deps, []string{"doctor", "--bad"}, 1, "", "factory: Unknown option '--bad'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- \"--bad\"\n")
	if calls != 0 {
		t.Fatal("probes ran for invalid arguments")
	}
	runCLI(t, deps, []string{"doctor"}, 1, "version\nversion\n", "factory: Invalid JSON in sandbox inventory.\n")
	if calls != 3 {
		t.Fatal(calls)
	}
}

func TestDoctorUnknownOptionQuoting(t *testing.T) {
	deps := Deps{Runner: RunnerFunc(func(context.Context, string, []string, ExecOptions) ([]byte, error) {
		t.Fatal("probes ran for invalid arguments")
		return nil, nil
	})}
	for _, test := range []struct{ arg, option string }{
		{"--=foo", "--=foo"},
		{"--a&b", "--a&b"},
		{"--a&b=foo", "--a&b"},
	} {
		want := "factory: Unknown option '" + test.option + "'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- \"" + test.option + "\"\n"
		runCLI(t, deps, []string{"doctor", test.arg}, 1, "", want)
	}
}

func TestDoctorUnknownAstralShortOption(t *testing.T) {
	runCLI(t, Deps{}, []string{"doctor", "-😀"}, 1, "", "factory: Unknown option '-�'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- \"-\\ud83d\"\n")
}

func TestCapturedRunnerRejectsOversizedStderr(t *testing.T) {
	if os.Getenv("OLYMPUS_TEST_WRITE_STDERR") == "1" {
		_, _ = os.Stderr.Write(make([]byte, (1<<20)+1))
		os.Exit(0)
	}
	runner := commandRunner{}
	opts := ExecOptions{Env: []string{"OLYMPUS_TEST_WRITE_STDERR=1"}, Failure: "safe failure"}
	out, err := runner.Run(context.Background(), os.Args[0], []string{"-test.run=^TestCapturedRunnerRejectsOversizedStderr$"}, opts)
	if err == nil || err.Error() != opts.Failure || len(out) != 0 {
		t.Fatalf("got (%q, %v)", out, err)
	}
}

func TestDoctorUnknownOptionUnicodeSeparators(t *testing.T) {
	for _, test := range []struct{ option, quote string }{
		{"--a\u2028b", "\"--a\u2028b\""},
		{"--a\u2029b", "\"--a\u2029b\""},
		{`--a\u2028b`, `"--a\\u2028b"`},
		{`--a\u2029b`, `"--a\\u2029b"`},
	} {
		want := "factory: Unknown option '" + test.option + "'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- " + test.quote + "\n"
		runCLI(t, Deps{}, []string{"doctor", test.option}, 1, "", want)
	}
}
