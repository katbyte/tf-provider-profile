package report

import "github.com/katbyte/tf-provider-profile/lib/results"

const (
	groupValidate = "validate"

	descPrivate = "the memory only this process holds (peak memory footprint on macos, anonymous rss on linux); unlike rss it leaves out the pages of the program file, so it does not move just because the binary grew"
)

// runtimeDefs are the metrics about what a running provider process costs: private memory, cpu, the go heap, and
// what each provider block of a configuration adds.
func runtimeDefs() []def {
	st := func(get func(*results.StartupResult) float64) func(*results.Result) (float64, bool) {
		return func(r *results.Result) (float64, bool) {
			if r.Startup == nil {
				return 0, false
			}
			v := get(r.Startup)
			return v, v > 0
		}
	}
	sc := func(get func(*results.SchemaResult) float64) func(*results.Result) (float64, bool) {
		return func(r *results.Result) (float64, bool) {
			if r.Schema == nil {
				return 0, false
			}
			v := get(r.Schema)
			return v, v > 0
		}
	}
	va := func(get func(*results.ValidateResult) float64) func(*results.Result) (float64, bool) {
		return func(r *results.Result) (float64, bool) {
			if r.Validate == nil {
				return 0, false
			}
			v := get(r.Validate)
			return v, v > 0
		}
	}
	// a validate run where every process was sent the schema has no block process, and the other way round
	cost := func(pick func(*results.ValidateResult) *results.ProcessCost, get func(*results.ProcessCost) float64) func(*results.Result) (float64, bool) {
		return func(r *results.Result) (float64, bool) {
			if r.Validate == nil {
				return 0, false
			}
			c := pick(r.Validate)
			if c == nil {
				return 0, false
			}
			v := get(c)
			return v, v > 0
		}
	}
	total := func(v *results.ValidateResult) *results.ProcessCost { return &v.Total }
	block := func(v *results.ValidateResult) *results.ProcessCost { return v.BlockProcess }
	schema := func(v *results.ValidateResult) *results.ProcessCost { return v.SchemaProcess }
	private := func(c *results.ProcessCost) float64 { return float64(c.PrivateBytes) }
	rss := func(c *results.ProcessCost) float64 { return float64(c.MaxRSSBytes) }
	cpu := func(c *results.ProcessCost) float64 { return c.CPUMs }
	instructions := func(c *results.ProcessCost) float64 { return float64(c.Instructions) }

	const scenario = "terraform validate of a small configuration with three provider blocks (two aliased) and a few resources each, offline"

	return []def{
		{"startup.private_bytes", "Private memory at handshake", "bytes", "startup", "median over the handshake runs of " + descPrivate, st(func(x *results.StartupResult) float64 { return float64(x.PrivateBytes) })},
		{"startup.cpu_ms", "CPU time to handshake", "ms", "startup", "user + system cpu of the provider from exec to the handshake line, median; on a many-core machine this is well above the wall time because the collector and init run in parallel", st(func(x *results.StartupResult) float64 { return x.CPUMs })},
		{"startup.instructions", "Instructions to handshake", "count", "startup", "instructions the provider retired from exec to the handshake (macos on apple silicon only), median; the same work as cpu time with far less noise", st(func(x *results.StartupResult) float64 { return float64(x.Instructions) })},
		{"startup.heap_live_bytes", "Live heap at handshake", "bytes", "startup", "what the go heap still holds once the provider is ready: the live heap after the last collection of a run with GOGC=10, where the collector runs every time the heap grows a tenth. the runtime reports whole megabytes", st(func(x *results.StartupResult) float64 { return float64(x.HeapLiveBytes) })},
		{"startup.nogc_private_bytes", "Allocated by handshake (GC off)", "bytes", "startup", "private memory of a run with GOGC=off, where nothing is freed: roughly everything the provider allocated to get ready, plus the runtime's own memory. undercounts for a release that sets its own gc percent", st(func(x *results.StartupResult) float64 { return float64(x.NoGCPrivateBytes) })},
		{"startup.gc_cycles", "Collections before handshake", "count", "startup", "garbage collections the provider ran before the handshake with its own gc settings (GODEBUG=gctrace=1); moves when the heap grows or the gc percent is changed", func(r *results.Result) (float64, bool) {
			// none at all is a real answer for a small provider, so the gc-off run stands for "this was measured"
			if r.Startup == nil || r.Startup.NoGCPrivateBytes == 0 {
				return 0, false
			}
			return float64(r.Startup.GCCycles), true
		}},

		{"schema.provider_private_bytes", "Provider private memory during schema fetch", "bytes", "schema", "peak for the provider process serving GetProviderSchema, median over the runs: " + descPrivate, sc(func(x *results.SchemaResult) float64 { return float64(x.ProviderPrivateBytes) })},
		{"schema.provider_private_over_startup_bytes", "Private memory added by serving the schema", "bytes", "schema", "provider private memory during the schema fetch less its private memory at the handshake: what building and sending the whole schema costs on top of starting", func(r *results.Result) (float64, bool) {
			if r.Schema == nil || r.Startup == nil || r.Schema.ProviderPrivateBytes == 0 || r.Startup.PrivateBytes == 0 {
				return 0, false
			}
			return float64(r.Schema.ProviderPrivateBytes - r.Startup.PrivateBytes), true
		}},
		{"schema.provider_cpu_ms", "Provider CPU during schema fetch", "ms", "schema", "user + system cpu of the provider process over a whole terraform providers schema, start included, median", sc(func(x *results.SchemaResult) float64 { return x.ProviderCPUMs })},
		{"schema.provider_instructions", "Provider instructions during schema fetch", "count", "schema", "instructions the provider process retired over a whole terraform providers schema (macos on apple silicon only), median", sc(func(x *results.SchemaResult) float64 { return float64(x.ProviderInstructions) })},

		{"validate.wall_med_ms", "Validate wall time (median)", "ms", groupValidate, scenario + ", end to end", va(func(x *results.ValidateResult) float64 { return x.WallMedMs })},
		{"validate.processes", "Provider processes per validate", "count", groupValidate, "provider processes terraform launched for the scenario: one to read the schema plus one per provider block", va(func(x *results.ValidateResult) float64 { return float64(x.Processes) })},
		{"validate.schema_processes", "Provider processes sent the schema", "count", groupValidate, "how many of those processes received GetProviderSchema; the rest are provider blocks terraform configured without asking for the schema again", va(func(x *results.ValidateResult) float64 { return float64(x.SchemaProcesses) })},
		{"validate.block_private_bytes", "Private memory per provider block process", "bytes", groupValidate, "mean peak private memory of the processes that were not sent the schema, median over the runs: what each further provider block of a configuration holds. " + descPrivate, cost(block, private)},
		{"validate.block_max_rss_bytes", "RSS per provider block process", "bytes", groupValidate, "mean peak resident memory of the processes that were not sent the schema", cost(block, rss)},
		{"validate.block_cpu_ms", "CPU per provider block process", "ms", groupValidate, "mean user + system cpu of a process that was not sent the schema: starting, then validating its provider block and resources", cost(block, cpu)},
		{"validate.block_instructions", "Instructions per provider block process", "count", groupValidate, "mean instructions retired by a process that was not sent the schema (macos on apple silicon only)", cost(block, instructions)},
		{"validate.schema_private_bytes", "Private memory of the schema process", "bytes", groupValidate, "peak private memory of the process terraform read the schema from during validate", cost(schema, private)},
		{"validate.schema_cpu_ms", "CPU of the schema process", "ms", groupValidate, "user + system cpu of the process terraform read the schema from during validate", cost(schema, cpu)},
		{"validate.total_private_bytes", "Private memory of all provider processes", "bytes", groupValidate, "sum of every provider process's peak private memory in one validate; the block processes run together, so this is close to what the providers hold at once", cost(total, private)},
		{"validate.total_max_rss_bytes", "RSS of all provider processes", "bytes", groupValidate, "sum of every provider process's peak resident memory in one validate; counts the shared pages of the binary once per process", cost(total, rss)},
		{"validate.total_cpu_ms", "CPU of all provider processes", "ms", groupValidate, "user + system cpu of every provider process in one validate", cost(total, cpu)},
		{"validate.total_instructions", "Instructions of all provider processes", "count", groupValidate, "instructions retired by every provider process in one validate (macos on apple silicon only)", cost(total, instructions)},
	}
}
