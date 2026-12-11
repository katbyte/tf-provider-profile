package stages

import (
	"bytes"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/katbyte/tf-provider-profile/lib/results"
)

const rpcPrepare = "PrepareProviderConfig"

func TestGCTrace(t *testing.T) {
	t.Parallel()

	trace := "some provider log line\n" +
		"gc 1 @0.012s 2%: 0.010+0.50+0.020 ms clock, 0.20+0.10/0.90/0.30+0.40 ms cpu, 3->4->2 MB, 4 MB goal, 0 MB stacks, 0 MB globals, 20 P\n" +
		"gc 2 @0.254s 0%: 0.059+2.8+0.052 ms clock, 1.1+0.76/7.0/2.9+1.0 ms cpu, 18->19->14 MB, 19 MB goal, 0 MB stacks, 0 MB globals, 20 P\n" +
		"gc 3 @0.285s 0%: 0.11+2.6+0.036 ms clock, 2.3+0.93/8.2/6.3+0.72 ms cpu, 27->29->21 MB, 29 MB goal, 0 MB stacks, 0 MB globals, 20 P (forced)\n"
	if cycles, live := gcTrace(trace); cycles != 3 || live != 21 {
		t.Errorf("gcTrace = %d cycles, %d MB live; want 3, 21", cycles, live)
	}
	if cycles, live := gcTrace("no collections here\n"); cycles != 0 || live != 0 {
		t.Errorf("gcTrace of a run without collections = %d, %d; want 0, 0", cycles, live)
	}
}

func TestForwardCountingRPCs(t *testing.T) {
	t.Parallel()

	received := func(rpc string) string {
		return `{"@caller":"tf5server/server.go:544","@level":"trace","@message":"Received request","@module":"sdk.proto","tf_req_id":"x","tf_rpc":"` + rpc + `"}` + "\n"
	}
	log := received(rpcGetProviderSchema) +
		`{"@level":"trace","@message":"Sending request downstream","tf_rpc":"GetProviderSchema"}` + "\n" + // not an arrival
		received("ValidateResourceTypeConfig") +
		"plain text the runtime printed\n" +
		received("ValidateResourceTypeConfig") +
		// longer than the reader's buffer: forwarded whole, and its tail must not be read as a line of its own
		`{"@message":"Served request","padding":"` + strings.Repeat("x", 300*1024) + `","@message":"Received request","tf_rpc":"Bogus"}` + "\n" +
		received(rpcPrepare)

	var forwarded bytes.Buffer
	rpcs := map[string]int{}
	forwardCountingRPCs(&forwarded, strings.NewReader(log), rpcs)

	if forwarded.String() != log {
		t.Errorf("stderr was not forwarded unchanged: %d bytes in, %d out", len(log), forwarded.Len())
	}
	want := map[string]int{rpcGetProviderSchema: 1, "ValidateResourceTypeConfig": 2, rpcPrepare: 1}
	if len(rpcs) != len(want) {
		t.Errorf("rpcs = %v, want %v", rpcs, want)
	}
	for rpc, n := range want {
		if rpcs[rpc] != n {
			t.Errorf("rpcs[%s] = %d, want %d", rpc, rpcs[rpc], n)
		}
	}
}

func TestSummariseValidateRun(t *testing.T) {
	t.Parallel()

	run := summariseValidateRun([]WrapRecord{
		{MaxRSS: 170, Private: 90, CPUMs: 220, Instructions: 17, RPCs: map[string]int{rpcGetProviderSchema: 1, "GetResourceIdentitySchemas": 1}},
		{MaxRSS: 160, Private: 80, CPUMs: 150, Instructions: 12, RPCs: map[string]int{rpcPrepare: 1, "ValidateResourceTypeConfig": 4}},
		{MaxRSS: 150, Private: 70, CPUMs: 160, Instructions: 14, RPCs: map[string]int{rpcPrepare: 1}},
	})
	if run.processes != 3 || run.schemaProcesses != 1 {
		t.Errorf("processes = %d of which %d sent the schema, want 3 and 1", run.processes, run.schemaProcesses)
	}
	if want := (results.ProcessCost{MaxRSSBytes: 480, PrivateBytes: 240, CPUMs: 530, Instructions: 43}); run.total != want {
		t.Errorf("total = %+v, want %+v", run.total, want)
	}
	if want := (results.ProcessCost{MaxRSSBytes: 170, PrivateBytes: 90, CPUMs: 220, Instructions: 17}); run.schemaProcess == nil || *run.schemaProcess != want {
		t.Errorf("schema process = %+v, want %+v", run.schemaProcess, want)
	}
	if want := (results.ProcessCost{MaxRSSBytes: 155, PrivateBytes: 75, CPUMs: 155, Instructions: 13}); run.blockProcess == nil || *run.blockProcess != want {
		t.Errorf("block process = %+v, want %+v", run.blockProcess, want)
	}
	if run.blockRPCs["ValidateResourceTypeConfig"] != 4 {
		t.Errorf("block rpcs = %v, want the first block process's", run.blockRPCs)
	}

	// a provider that does not let terraform skip the schema: every process is a schema process
	all := summariseValidateRun([]WrapRecord{
		{Private: 90, RPCs: map[string]int{rpcGetProviderSchema: 1}},
		{Private: 95, RPCs: map[string]int{rpcGetProviderSchema: 1, rpcPrepare: 1}},
	})
	if all.schemaProcesses != 2 || all.blockProcess != nil || all.schemaProcess == nil || all.schemaProcess.PrivateBytes != 95 {
		t.Errorf("all-schema run = %+v (schema %+v), want 2 schema processes, the largest kept, and no block process", all, all.schemaProcess)
	}
}

func TestReadProcUsage(t *testing.T) {
	t.Parallel()

	u, ok := readProcUsage(os.Getpid())
	switch runtime.GOOS {
	case "darwin", "linux":
		if !ok || u.Private < 1<<20 {
			t.Errorf("readProcUsage(self) = %+v, %v; want at least a megabyte of private memory", u, ok)
		}
	default:
		if ok {
			t.Errorf("readProcUsage(self) = %+v on %s, want unsupported", u, runtime.GOOS)
		}
	}

	w := watchProc(os.Getpid())
	if got := w.Stop(true); (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && got.Private < 1<<20 {
		t.Errorf("watchProc(self).Stop = %+v, want at least a megabyte of private memory", got)
	}
}

func TestScenarios(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"azurerm", "azuread"} {
		b, err := scenarios.ReadFile("scenarios/" + name + ".tf")
		if err != nil {
			t.Fatalf("no scenario for %s: %v", name, err)
		}
		if n := len(reProviderBlock.FindAll(b, -1)); n < 2 {
			t.Errorf("%s scenario has %d provider blocks, want an aliased one at least", name, n)
		}
		if !bytes.Contains(b, []byte("alias")) {
			t.Errorf("%s scenario has no aliased provider block", name)
		}
	}
}
