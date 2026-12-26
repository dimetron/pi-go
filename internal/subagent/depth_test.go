package subagent

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestDepthLimit(t *testing.T) {
	cases := []struct {
		depth, max string
		want       bool
	}{
		{"", "", true},         // top level, default limit 1
		{"0", "", true},        //
		{"1", "", false},       // a child at the default limit
		{"1", "2", true},       // limit raised
		{"2", "2", false},      //
		{"junk", "junk", true}, // unparseable falls back to defaults
		{"0", "0", false},      // 0 disables spawning
	}
	for _, c := range cases {
		t.Setenv(EnvDepth, c.depth)
		t.Setenv(EnvMaxDepth, c.max)
		if got := CanSpawn(); got != c.want {
			t.Errorf("depth=%q max=%q: CanSpawn = %v, want %v", c.depth, c.max, got, c.want)
		}
	}
}

func TestChildEnvIncrementsDepth(t *testing.T) {
	t.Setenv(EnvDepth, "1")
	var got []string
	for _, e := range ChildEnv(4) {
		if strings.HasPrefix(e, EnvDepth+"=") {
			got = append(got, e)
		}
	}
	if len(got) != 1 || got[0] != EnvDepth+"=2" {
		t.Errorf("depth entries = %v, want exactly PI_SUBAGENT_DEPTH=2", got)
	}
}

func TestSpawnParsesUsageFromMessageEnd(t *testing.T) {
	s := &Spawner{PiBinary: fakePi(t, `
printf '{"type":"message_end","usage":{"input_tokens":7,"output_tokens":3,"cached_tokens":2,"total_tokens":10,"cost_usd":0.25}}\n'
printf '{"type":"message_end"}\n'
`)}
	proc, err := s.Spawn(context.Background(), SpawnOpts{Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	var usages []*Usage
	for ev := range proc.Events() {
		if ev.Type == "message_end" {
			usages = append(usages, ev.Usage)
		}
	}
	if _, err := proc.Wait(); err != nil {
		t.Fatal(err)
	}
	if len(usages) != 2 || usages[0] == nil || *usages[0] != (Usage{InputTokens: 7, OutputTokens: 3, CachedTokens: 2, TotalTokens: 10, CostUSD: 0.25}) || usages[1] != nil {
		t.Errorf("usages = %+v", usages)
	}
}

// TestHelperExit is not a test: it is the child TestIsKilledBySignalTellsExitFromKill
// starts, to exit with a chosen code on any OS.
func TestHelperExit(t *testing.T) {
	code := os.Getenv("PI_TEST_HELPER_EXIT")
	if code == "" {
		t.Skip("helper process")
	}
	n, _ := strconv.ParseUint(code, 10, 32)
	os.Exit(int(n))
}

func helperExit(code uint32) error {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperExit$")
	cmd.Env = append(os.Environ(), "PI_TEST_HELPER_EXIT="+strconv.FormatUint(uint64(code), 10))
	return cmd.Run()
}

func TestIsKilledBySignalTellsExitFromKill(t *testing.T) {
	if isKilledBySignal(helperExit(3)) {
		t.Error("a plain non-zero exit is not a kill")
	}
	if runtime.GOOS == "windows" {
		// No signals: the OS ends a process with an NTSTATUS code, here
		// STATUS_CONTROL_C_EXIT, which is what a console Ctrl-C or close gives.
		if !isKilledBySignal(helperExit(0xC000013A)) {
			t.Error("an NTSTATUS termination is a kill")
		}
		return
	}
	kill := exec.Command("sh", "-c", "kill -9 $$").Run()
	if !isKilledBySignal(kill) {
		t.Error("SIGKILL is a kill")
	}
}
