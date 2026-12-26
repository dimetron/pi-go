package subagent

import (
	"context"
	"os/exec"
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

func TestIsKilledBySignalTellsExitFromKill(t *testing.T) {
	exit := exec.Command("sh", "-c", "exit 3").Run()
	if isKilledBySignal(exit) {
		t.Error("a plain non-zero exit is not a kill")
	}
	kill := exec.Command("sh", "-c", "kill -9 $$").Run()
	if !isKilledBySignal(kill) {
		t.Error("SIGKILL is a kill")
	}
}
