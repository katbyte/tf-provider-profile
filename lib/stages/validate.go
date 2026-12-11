package stages

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"

	"github.com/katbyte/tf-provider-profile/lib/provider"
	"github.com/katbyte/tf-provider-profile/lib/results"
)

// one configuration per provider, named <provider>.tf. A provider without one has no validate stage.
//
//go:embed scenarios/*.tf
var scenarios embed.FS

const rpcGetProviderSchema = "GetProviderSchema"

var reProviderBlock = regexp.MustCompile(`(?m)^provider "`)

// validateStage runs `terraform validate` on the provider's scenario: a few provider blocks, all but one aliased,
// each with a handful of resources. Nothing is contacted and no credentials are needed. Terraform starts one provider
// process to read the schema and one more per provider block, so unlike the schema stage this shows what every
// further block of a real configuration costs: whether its process is sent the whole schema, how much memory it
// holds either way, and the cpu it spends validating.
func (r *Runner) validateStage(ctx context.Context, res *results.Result) (string, error) {
	scenario, err := scenarios.ReadFile("scenarios/" + r.P.Name + ".tf")
	if errors.Is(err, fs.ErrNotExist) {
		res.Validate = nil
		return "skipped: no scenario for " + r.P.Name, nil
	}
	if err != nil {
		return "", err
	}
	h, err := r.newTFHarness(ctx, res, filepath.Join(r.P.CacheDir, "validate", res.Version), string(scenario))
	if err != nil {
		return "", err
	}

	runs := max(r.Opts.Runs, 1)
	var times []float64
	var perRun []validateRun
	for range runs {
		_, ms, recs, err := h.run(ctx, r.Opts.Timeout, "validate", "-no-color")
		if err != nil {
			return "", err
		}
		if len(recs) == 0 {
			return "", errors.New("terraform validate launched no provider process")
		}
		times = append(times, ms)
		perRun = append(perRun, summariseValidateRun(recs))
	}

	sum := sha256.Sum256(scenario)
	vr := &results.ValidateResult{
		Platform:         provider.NativePlatform(),
		TerraformVersion: h.version,
		Scenario:         hex.EncodeToString(sum[:4]),
		ProviderBlocks:   len(reProviderBlock.FindAllIndex(scenario, -1)),
		Runs:             runs,
		WallMinMs:        minOf(times),
		WallMedMs:        median(times),
		BlockRPCs:        perRun[0].blockRPCs,
	}
	pick := func(get func(validateRun) *results.ProcessCost) *results.ProcessCost {
		var rss, private, cpu, instructions []float64
		for _, run := range perRun {
			if c := get(run); c != nil {
				rss = append(rss, float64(c.MaxRSSBytes))
				private = append(private, float64(c.PrivateBytes))
				cpu = append(cpu, c.CPUMs)
				instructions = append(instructions, float64(c.Instructions))
			}
		}
		if len(rss) == 0 {
			return nil
		}
		return &results.ProcessCost{MaxRSSBytes: int64(median(rss)), PrivateBytes: int64(median(private)), CPUMs: median(cpu), Instructions: int64(median(instructions))}
	}
	var processes, schemaProcesses []float64
	for _, run := range perRun {
		processes = append(processes, float64(run.processes))
		schemaProcesses = append(schemaProcesses, float64(run.schemaProcesses))
	}
	vr.Processes, vr.SchemaProcesses = int(median(processes)), int(median(schemaProcesses))
	vr.Total = *pick(func(run validateRun) *results.ProcessCost { return &run.total })
	vr.SchemaProcess = pick(func(run validateRun) *results.ProcessCost { return run.schemaProcess })
	vr.BlockProcess = pick(func(run validateRun) *results.ProcessCost { return run.blockProcess })
	res.Validate = vr

	block := "none"
	if vr.BlockProcess != nil {
		block = fmt.Sprintf("%s private, %.0fms cpu", humanBytes(vr.BlockProcess.PrivateBytes), vr.BlockProcess.CPUMs)
	}
	return fmt.Sprintf("%.0fms (min %.0fms) %d blocks, %d processes of which %d sent the schema; all: %s private, %.0fms cpu; per block process: %s; tf %s",
		vr.WallMedMs, vr.WallMinMs, vr.ProviderBlocks, vr.Processes, vr.SchemaProcesses, humanBytes(vr.Total.PrivateBytes), vr.Total.CPUMs, block, h.version), nil
}

// validateRun is one `terraform validate`: its provider processes split by whether they were sent the schema.
type validateRun struct {
	processes, schemaProcesses int
	total                      results.ProcessCost
	schemaProcess              *results.ProcessCost // the largest of the processes sent GetProviderSchema
	blockProcess               *results.ProcessCost // the mean of the ones that were not
	blockRPCs                  map[string]int       // what the first of those was asked
}

func summariseValidateRun(recs []WrapRecord) validateRun {
	run := validateRun{processes: len(recs)}
	var blocks int
	var blockSum results.ProcessCost
	for _, rec := range recs {
		c := results.ProcessCost{MaxRSSBytes: rec.MaxRSS, PrivateBytes: rec.Private, CPUMs: rec.CPUMs, Instructions: rec.Instructions}
		addCost(&run.total, c)
		if rec.RPCs[rpcGetProviderSchema] > 0 {
			run.schemaProcesses++
			if run.schemaProcess == nil || c.PrivateBytes > run.schemaProcess.PrivateBytes {
				run.schemaProcess = &c
			}
			continue
		}
		blocks++
		addCost(&blockSum, c)
		if run.blockRPCs == nil {
			run.blockRPCs = rec.RPCs
		}
	}
	if blocks > 0 {
		n := int64(blocks)
		run.blockProcess = &results.ProcessCost{MaxRSSBytes: blockSum.MaxRSSBytes / n, PrivateBytes: blockSum.PrivateBytes / n, CPUMs: blockSum.CPUMs / float64(blocks), Instructions: blockSum.Instructions / n}
	}
	return run
}

func addCost(to *results.ProcessCost, c results.ProcessCost) {
	to.MaxRSSBytes += c.MaxRSSBytes
	to.PrivateBytes += c.PrivateBytes
	to.CPUMs += c.CPUMs
	to.Instructions += c.Instructions
}
