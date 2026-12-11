package stages

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katbyte/tf-provider-profile/lib/provider"
	"github.com/katbyte/tf-provider-profile/lib/results"
)

// tfHarness runs terraform against one release of the provider without installing it: a dev_overrides cli config
// points terraform at a wrapper script, so terraform launches the real provider through `tfpp _wrap` and every
// provider process leaves a record of what it cost, rather than terraform's own figures being all there is.
type tfHarness struct {
	tf      string // absolute path of the terraform binary
	version string // terraform's version
	dir     string // working directory holding main.tf
	out     string // where the shim appends its records
	env     []string
}

// newTFHarness writes mainTF and the override config into dir and resolves terraform.
func (r *Runner) newTFHarness(ctx context.Context, res *results.Result, dir, mainTF string) (*tfHarness, error) {
	bin, err := r.binaryPath(res.Version, provider.NativePlatform())
	if err != nil {
		return nil, fmt.Errorf("native (%s) binary not downloaded: %w", provider.NativePlatform(), err)
	}
	tf := r.Opts.Terraform
	if tf == "" {
		tf = "terraform"
	}
	tfPath, err := exec.LookPath(tf)
	if err != nil {
		return nil, fmt.Errorf("terraform not found: %w", err)
	}
	// the command runs from dir, so a relative --terraform must be resolved first
	if tfPath, err = filepath.Abs(tfPath); err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}

	pluginDir := filepath.Join(dir, "plugin")
	if err := os.MkdirAll(pluginDir, 0o750); err != nil {
		return nil, err
	}
	h := &tfHarness{tf: tfPath, dir: dir, out: filepath.Join(dir, "processes.jsonl")}
	_ = os.Remove(h.out)

	files := map[string]string{
		filepath.Join(dir, "main.tf"):              mainTF,
		filepath.Join(dir, "terraformrc"):          fmt.Sprintf("provider_installation {\n  dev_overrides { %q = %q }\n  direct {}\n}\n", r.P.Source, pluginDir),
		filepath.Join(pluginDir, r.P.BinaryName()): wrapperScript(self, h.out, bin),
	}
	for p, content := range files {
		mode := os.FileMode(0o600)
		if strings.HasPrefix(p, pluginDir) {
			mode = 0o700
		}
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			return nil, err
		}
	}

	if h.version, err = terraformVersion(ctx, tfPath); err != nil {
		return nil, err
	}
	h.env = append(os.Environ(),
		"TF_CLI_CONFIG_FILE="+filepath.Join(dir, "terraformrc"),
		"TF_IN_AUTOMATION=1",
		"TF_LOG=",
		"TF_PLUGIN_CACHE_DIR=",
		"CHECKPOINT_DISABLE=1",
	)
	return h, nil
}

// run executes one terraform command and returns its stdout, wall time in ms, and the records of the provider
// processes it launched.
func (h *tfHarness) run(ctx context.Context, timeout time.Duration, args ...string) (stdout []byte, ms float64, recs []WrapRecord, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, nil, err
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	_ = os.Remove(h.out)
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, h.tf, args...)
	cmd.Dir = h.dir
	cmd.Env = h.env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	start := time.Now()
	err = cmd.Run()
	ms = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		return nil, 0, nil, fmt.Errorf("terraform %s: %w: %s", strings.Join(args, " "), err, lastLines(errBuf.String()+outBuf.String(), 8))
	}
	if recs, err = readWrapRecords(h.out); err != nil {
		return nil, 0, nil, fmt.Errorf("terraform %s: no record of the provider processes: %w", strings.Join(args, " "), err)
	}
	return outBuf.Bytes(), ms, recs, nil
}

// schemaStage runs `terraform providers schema -json` against the release and records wall time, what the provider
// process serving it cost, the schema json size and what the schema contains.
func (r *Runner) schemaStage(ctx context.Context, res *results.Result) (string, error) {
	dir := filepath.Join(r.P.SchemaDir(), res.Version)
	mainTF := fmt.Sprintf("terraform {\n  required_providers {\n    %s = { source = %q }\n  }\n}\n", r.P.Name, r.P.Source)
	h, err := r.newTFHarness(ctx, res, dir, mainTF)
	if err != nil {
		return "", err
	}
	tfVersion := h.version

	runs := max(r.Opts.Runs, 1)
	var times, private, cpu, instructions []float64
	var out []byte
	var maxRSS int64
	for i := range runs {
		stdout, ms, recs, rerr := h.run(ctx, r.Opts.Timeout, "providers", "schema", "-json")
		if rerr != nil {
			return "", rerr
		}
		times = append(times, ms)
		if i == 0 {
			out = stdout
		}
		// one provider process per run; were there ever more, the one that served the schema is the largest
		var top WrapRecord
		for _, rec := range recs {
			maxRSS = max(maxRSS, rec.MaxRSS)
			if rec.Private >= top.Private {
				top = rec
			}
		}
		private = append(private, float64(top.Private))
		cpu = append(cpu, top.CPUMs)
		instructions = append(instructions, float64(top.Instructions))
	}

	sr, err := parseSchema(out, r.P.Source)
	if err != nil {
		return "", err
	}
	sr.Platform = provider.NativePlatform()
	sr.TerraformVersion = tfVersion
	sr.Runs = runs
	sr.WallMinMs = minOf(times)
	sr.WallMedMs = median(times)
	sr.ProviderMaxRSSBytes = maxRSS
	sr.ProviderPrivateBytes = int64(median(private))
	sr.ProviderCPUMs = median(cpu)
	sr.ProviderInstructions = int64(median(instructions))
	sr.JSONBytes = int64(len(out))
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write(out)
	_ = gw.Close()
	sr.GzipBytes = int64(gz.Len())
	res.Schema = sr

	// keep the schema json for later digging, gzipped
	_ = os.WriteFile(filepath.Join(dir, "schema.json.gz"), gz.Bytes(), 0o600)

	return fmt.Sprintf("%.0fms (min %.0fms) rss %s private %s cpu %.0fms json %s r=%d d=%d attrs=%d tf %s",
		sr.WallMedMs, sr.WallMinMs, humanBytes(sr.ProviderMaxRSSBytes), humanBytes(sr.ProviderPrivateBytes), sr.ProviderCPUMs, humanBytes(sr.JSONBytes), sr.Resources, sr.DataSources, sr.Attributes, tfVersion), nil
}

// ReparseSchema re-derives the schema counts of every stored result from the cached schema json, keeping the
// timings, so counts added to tfpp later do not need terraform re-run.
func (r *Runner) ReparseSchema(all []*results.Result) (int, error) {
	n := 0
	for _, res := range all {
		if res.Schema == nil {
			continue
		}
		gz, err := os.ReadFile(filepath.Join(r.P.SchemaDir(), res.Version, "schema.json.gz"))
		if err != nil {
			continue
		}
		zr, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			return n, fmt.Errorf("%s: %w", res.Version, err)
		}
		raw, err := io.ReadAll(zr)
		if err != nil {
			return n, fmt.Errorf("%s: %w", res.Version, err)
		}
		sr, err := parseSchema(raw, r.P.Source)
		if err != nil {
			return n, fmt.Errorf("%s: %w", res.Version, err)
		}
		old := res.Schema
		sr.Platform, sr.TerraformVersion, sr.Runs = old.Platform, old.TerraformVersion, old.Runs
		sr.WallMinMs, sr.WallMedMs, sr.ProviderMaxRSSBytes = old.WallMinMs, old.WallMedMs, old.ProviderMaxRSSBytes
		sr.ProviderPrivateBytes, sr.ProviderCPUMs, sr.ProviderInstructions = old.ProviderPrivateBytes, old.ProviderCPUMs, old.ProviderInstructions
		sr.JSONBytes, sr.GzipBytes = old.JSONBytes, old.GzipBytes
		res.Schema = sr
		if err := r.Store.Save(res); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func terraformVersion(ctx context.Context, tf string) (string, error) {
	out, err := exec.CommandContext(ctx, tf, "version", "-json").Output()
	if err != nil {
		return "", fmt.Errorf("terraform version: %w", err)
	}
	var v struct {
		TerraformVersion string `json:"terraform_version"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", fmt.Errorf("parsing terraform version: %w", err)
	}
	return v.TerraformVersion, nil
}

type schemaJSON struct {
	ProviderSchemas map[string]struct {
		Provider      schemaBlockWrap            `json:"provider"`
		Resources     map[string]schemaBlockWrap `json:"resource_schemas"`
		DataSources   map[string]schemaBlockWrap `json:"data_source_schemas"`
		Ephemeral     map[string]schemaBlockWrap `json:"ephemeral_resource_schemas"`
		ListResources map[string]schemaBlockWrap `json:"list_resource_schemas"`
		Actions       map[string]json.RawMessage `json:"action_schemas"`
		Functions     map[string]json.RawMessage `json:"functions"`
		Identities    map[string]json.RawMessage `json:"resource_identity_schemas"`
	} `json:"provider_schemas"`
}

type schemaBlockWrap struct {
	Version int         `json:"version"`
	Block   schemaBlock `json:"block"`
}

type schemaBlock struct {
	Attributes map[string]struct {
		Deprecated  bool   `json:"deprecated"`
		Required    bool   `json:"required"`
		Optional    bool   `json:"optional"`
		Computed    bool   `json:"computed"`
		Sensitive   bool   `json:"sensitive"`
		WriteOnly   bool   `json:"write_only"`
		Description string `json:"description"`
	} `json:"attributes"`
	BlockTypes map[string]struct {
		Block schemaBlock `json:"block"`
	} `json:"block_types"`
}

// walk accumulates the block's attributes into sr and returns how many it found, nested blocks included.
func (b schemaBlock) walk(depth int, sr *results.SchemaResult) int {
	if depth > sr.MaxDepth {
		sr.MaxDepth = depth
	}
	n := len(b.Attributes)
	sr.Attributes += n
	for _, a := range b.Attributes {
		if a.Deprecated {
			sr.DeprecatedAttrs++
		}
		if a.Required {
			sr.AttrsRequired++
		}
		if a.Optional {
			sr.AttrsOptional++
		}
		if a.Computed {
			sr.AttrsComputed++
		}
		if a.Sensitive {
			sr.AttrsSensitive++
		}
		if a.WriteOnly {
			sr.AttrsWriteOnly++
		}
		if a.Description != "" {
			sr.AttrsDescribed++
		}
	}
	sr.Blocks += len(b.BlockTypes)
	for _, bt := range b.BlockTypes {
		n += bt.Block.walk(depth+1, sr)
	}
	return n
}

func parseSchema(out []byte, source string) (*results.SchemaResult, error) {
	var sj schemaJSON
	if err := json.Unmarshal(out, &sj); err != nil {
		return nil, fmt.Errorf("parsing schema json: %w", err)
	}
	sr := &results.SchemaResult{}
	found := false
	for addr, ps := range sj.ProviderSchemas {
		if !strings.HasSuffix(addr, "/"+source) {
			continue
		}
		found = true
		sr.Resources = len(ps.Resources)
		sr.DataSources = len(ps.DataSources)
		sr.EphemeralResources = len(ps.Ephemeral)
		sr.ListResources = len(ps.ListResources)
		sr.Actions = len(ps.Actions)
		sr.Functions = len(ps.Functions)
		sr.IdentityResources = len(ps.Identities)
		sr.ProviderAttributes = len(ps.Provider.Block.Attributes)
		sizes := make([]results.NamedCount, 0, len(ps.Resources))
		for name, r := range ps.Resources {
			n := r.Block.walk(1, sr)
			sizes = append(sizes, results.NamedCount{Name: name, Count: n})
			if r.Version > 0 {
				sr.ResourcesWithMigrations++
			}
		}
		for _, d := range ps.DataSources {
			d.Block.walk(1, sr)
		}
		if len(sizes) > 0 {
			slices.SortFunc(sizes, func(a, b results.NamedCount) int { return cmp.Or(b.Count-a.Count, strings.Compare(a.Name, b.Name)) })
			sr.ResourceAttrsMax = sizes[0].Count
			sr.ResourceAttrsMedian = sizes[len(sizes)/2].Count
			sr.LargestResources = sizes[:min(5, len(sizes))]
		}
	}
	if !found {
		return nil, fmt.Errorf("provider %s not present in schema output", source)
	}
	return sr, nil
}
