package main

import (
	"os"
	"path/filepath"
	"testing"

	cli "gopkg.in/urfave/cli.v1"
)

func TestLiveTraceFlags(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(`[Eth]
VMTrace = "callTracer"
VMTraceJsonConfig = '{"path":"toml"}'
`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		args            []string
		tracer, options string
	}{
		{"disabled", nil, "", ""},
		{"TOML", []string{"--config", path}, "callTracer", `{"path":"toml"}`},
		{"flags", []string{"--vmtrace", "callTracer", "--vmtrace.jsonconfig", `{"path":"cli"}`}, "callTracer", `{"path":"cli"}`},
		{"override", []string{"--config", path, "--vmtrace.jsonconfig", `{"path":"cli"}`}, "callTracer", `{"path":"cli"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := cli.NewApp()
			cmd.Flags = app.Flags
			cmd.Action = func(ctx *cli.Context) error {
				stack, cfg := makeConfigNode(ctx)
				defer stack.Close()
				if cfg.Eth.VMTrace != tc.tracer || cfg.Eth.VMTraceJsonConfig != tc.options {
					t.Fatalf("got tracer %q and config %q", cfg.Eth.VMTrace, cfg.Eth.VMTraceJsonConfig)
				}
				return nil
			}
			if err := cmd.Run(append([]string{"geth", "--datadir", t.TempDir()}, tc.args...)); err != nil {
				t.Fatal(err)
			}
		})
	}
}
