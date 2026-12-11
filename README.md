# tfpp - terraform provider profiler

**Live report: <https://katbyte.github.io/tf-provider-profile/>**

`tfpp` downloads every release of a terraform provider and records how it has changed over time, then renders an
interactive report. It was written to answer "how has the azurerm provider's binary size changed" and grew into
everything that can be measured for free from a release zip, the provider's git tag, and a short terraform run.

## What it measures

| stage      | source            | cost        | records |
|------------|-------------------|-------------|---------|
| `download` | releases.hashicorp.com | network | release zips for each `--platforms` entry into `.cache/<provider>/binaries/<version>/`; a stage that needs a binary extracts it into `<platform>/`, and once a release's stages ran the extracted binaries are removed again (`--keep-binaries` keeps them): an aws binary is four times its zip |
| `binary`   | the zip + binary  | <1s         | compressed and uncompressed size, go version, linked modules and their versions, build settings, object-file sections (text, rodata, pclntab, ...), function and package counts, and text bytes attributed to every module, provider service package and large package (via the pclntab, which survives stripping) |
| `startup`  | the native binary | ~2s         | time from exec to the go-plugin handshake line, no terraform involved, and what the launch cost the process: peak RSS, private memory (the peak memory footprint on macOS, anonymous RSS on Linux - unlike RSS it leaves out the pages of the program file, so it does not move just because the binary grew), CPU time and instructions retired; package init time, heap and allocations from `GODEBUG=inittrace=1` with the most expensive packages; and the go heap from `GODEBUG=gctrace=1`: collections before the handshake, the live heap once ready (a `GOGC=10` run) and roughly everything allocated on the way (the private memory of a `GOGC=off` run) |
| `schema`   | terraform         | ~2s         | wall time of `terraform providers schema -json`, the provider's own peak RSS, private memory, CPU time and instructions while serving it (terraform launches the provider through a `tfpp _wrap` shim), schema json size, and counts of resources, data sources, ephemeral/list resources, actions, functions, attributes, blocks, deprecated attributes and nesting depth; required/optional/computed/sensitive/write-only/described attribute counts, resources with state migrations (schema version > 0), and the largest resources by attribute count |
| `validate` | terraform         | ~4s         | `terraform validate`, offline, of a small configuration with three provider blocks (two aliased) and a few resources each (`lib/stages/scenarios/<provider>.tf`; providers without one skip the stage). Terraform starts one provider process to read the schema and one more per provider block, so this records what each further block costs: how many processes ran and how many were sent `GetProviderSchema` (read from the request log every provider writes to stderr), and the peak RSS, private memory, CPU time and instructions of the schema process, of a block process, and of all of them together |
| `source`   | git checkout of the tag | ~10s  | go lines/files (tests, vendor and code-only split), tree size, service packages, typed vs untyped resources and data sources, how many of them have moved from the flat service package into a package of their own (the per-resource folder layout azurerm adopted from v5.10.0, where one resource is `resource.go` plus `r_*.go` and is still counted once), test functions, deprecated resources, resource files without a test file, nolint and TODO counts, per-service typed and go-azure-sdk migration completion, tag-to-release lag, documented resources/data sources/ephemeral/list/actions/functions, go.mod direct/indirect deps, go.sum lines, go version, and since the previous release: commits, authors, files changed, lines added/removed, days elapsed, changelog entries by section |
| `build`    | git checkout      | minutes     | **sampled** - clean build time with an isolated, emptied `GOCACHE`, warm rebuild time (link cost), stripped build time, the local unstripped/stripped binary sizes, and what the clean build cost besides wall time: cpu time, the largest process's peak RSS (and the link's on its own), the size of the build cache it leaves, the peak size of go's scratch directory, and a rebuild after editing one resource of the largest service (with and without the link); using the go toolchain pinned by the release's `.go-version` |
| `lint`     | git checkout      | many minutes | **sampled** - cold `golangci-lint run ./...` time and issue count, using the provider's own custom golangci binary when it has one (azurerm's `make golangci-with-modules`), otherwise the one on PATH |

Timing stages run against the native platform's binary. Everything is stored as one json per release under
`.cache/<provider>/results/` and stages that already completed are skipped on rerun, so `tfpp run` can be run
whenever a new release appears.

## Usage

```sh
make build

# everything since 2024-07-01 (the default), build+lint for every 4th release
./tfpp run --sample 4

# just the cheap stages, all releases
./tfpp run --stages download,binary,startup,schema,validate,source

# one release, redo it
./tfpp run --versions v5.4.0 --force

# what has and hasn't run
./tfpp releases

# regenerate the report from cached results
./tfpp report
open reports/azurerm/index.html
```

The providers to profile are listed in `.tfpp.yml` (name, github repo, and optionally `sample`, the provider's own
`--sample` when none is given: aws is profiled at every 8th release for the expensive stages, since building and
unit testing one takes close to an hour); `tfpp run` without `--provider` loops over all of them, and so does the
weekly pages workflow. The same file holds shared flag defaults keyed by flag name.
Machine specific settings go in the gitignored `.tfpp.local.yml`, which is merged over it, e.g.
`terraform: .cache/tools/terraform/terraform`; `TFPP_*` environment variables and flags override both.

The schema stage uses whatever `terraform` is on PATH unless `--terraform` points elsewhere. Older terraform
versions do not include ephemeral/list resources, actions or functions in `providers schema -json`, so for those
counts use a current terraform; the version used is recorded with each result.

`.tfpp.yml` lists azurerm, azuread and aws. Other providers work too (`tfpp -p google run`, or add them to the list),
but the source stage only reads resources the way it knows how:

- **azurerm and azuread** declare a resource as a plugin-sdk constructor or a typed sdk struct, so "typed" is the typed
  sdk; the source stage also tracks their sdk families (go-azure-sdk, kermit, giovanni, track1), preflight (azurerm)
  and the per-resource folder layout (azurerm from v5.10.0)
- **aws** annotates each resource, data source, list resource, ephemeral and action with a comment its code generator
  reads (`// @SDKResource("aws_vpc")`, `// @FrameworkResource(...)`, `// @Tags`, ...). Counting those matches the
  schema exactly. For aws "typed" is terraform-plugin-framework and "untyped" plugin-sdk, and the sdk families are
  aws-sdk-go v1 and v2. Identity is not counted from aws source, since not every identity was annotated when it was
  introduced; the schema stage's identity coverage is exact for every provider
- any other provider is read the azure way, which finds what follows the same conventions and nothing else

The report only shows a provider the metrics that apply to it (`metricProviders` in `lib/report/metrics_providers.go`),
under its own names where its terms differ (`providerLabels`), plus the metrics only it has. Each provider's
`validate` scenario is `lib/stages/scenarios/<provider>.tf`.

The build, test and pr-check stages need no containers: every provider gets its own build cache, GOPATH, tool
directory and lint cache under `.cache/<provider>/`, the toolchain is the one the release's `.go-version` pins
(`GOTOOLCHAIN`), and stages run one at a time. Makefiles that install their own toolchain are pointed at it
(`GO_VER=go` for aws, whose `make test` otherwise installs `golang.org/dl` wrappers into `~/go` and `~/sdk`); the
test stage puts that toolchain's `bin` first on `PATH`, since aws's `make test` starts with a gofmt check that the
host's newer gofmt fails on older releases; and `TMPDIR` is pointed at the measured scratch directory along with
`GOTMPDIR`, since aws moves its build scratch under `$TMPDIR` on macOS. From v6.27.0 to v6.66.0 that scratch is a
hard-coded `/tmp/terraform-aws-build-<pid>` instead (its own `GOCACHE` included, 40GB and more for a full unit test
run), which the scratch sampling picks up as well. A container would mean a linux VM on a mac, and timings incomparable with every other release.

## Report

`reports/index.html` is the combined page for every provider under `data/`; `reports/<provider>/` holds the same
page for one provider plus `data.json` and `data.csv`. All open from disk. The combined page opens on the first
provider listed in `.tfpp.yml`; the selector in the title switches provider, or shows `all` of them overlaid.

The sidebar is a tree: **enabled** lists what is on the page, **presets** add bundles (size, memory, runtime memory, speed, binary
make-up, schema, source, typed migration, folder layout, churn, build & lint, build cost) as combined charts, and the catalogue below is
collapsed by area and platform. With `all` providers shown, each of the three is grouped by provider, and a preset
adds the panels of the provider it is ticked under. Every metric has a unit (bytes, ms, s, count, pct, ...) which is the "value type"
used to decide what can share an axis.

The layout selector in the header switches the whole page between built-in views - **default** (the overview),
**runtime (memory & cpu)**, **build & test**, **migration status** (sdk, typed, list, identity, preflight, folder
layout), **schema & docs**, **size & dependencies** and **code & churn** - and layouts saved in this browser. A view
replaces the panels; a preset adds to them.

Views:

- **panels** - one chart per group. Drag a panel onto another to combine them into one chart (same unit shares the
  axis, a second unit goes on a right axis), **stack** piles same-unit metrics on top of each other, **split**
  separates them again, and the x in a legend entry removes a metric. **undo** / **redo** (cmd/ctrl+Z,
  shift+cmd/ctrl+Z) step back and forth through every change to the panels, a drag and drop included.
- **one chart per unit** - everything selected, grouped by unit on real axes.
- **two axes** - everything on one chart with L/R toggles per metric under "enabled".
- **% change** - every metric relative to its first release, for comparing shapes.
- **per-release change** - bars of what each release changed, with the largest jump called out.

Right-click any point to **ask an AI** about it: the menu builds a prompt with the hovered chart's numbers for that
release and the previous one, the markers that fired (toolchain, dependency, sdk changes), and the diff, changelog
and release links, then hands it to Claude, ChatGPT or Perplexity in a new tab, or copies it for anything else.

The provider dropdown top-left switches between providers, or **all**, which puts each provider at the top of the
tree and lets metrics from different providers share a chart. The **range** selector windows every chart to a run
of releases. Below the charts, **compare two releases** lists
every metric side by side for any two releases, and the **binary composition** section shows where the text comes
from by module, provider service package and object-file section, plus the modules that moved most. Everything is
kept in the url hash so a view can be bookmarked or shared.

## Refreshing all data on one machine

Timing numbers (startup, schema, build, lint) only compare well when every release was measured on the same machine
doing nothing else, so the reference data set is produced by one dedicated box rather than the weekly workflow. On
that machine, after cloning or pulling:

```sh
make full          # every provider in .tfpp.yml, every release, every stage, no sampling, --force: many hours
make update        # the same, but only releases that have no results yet (what to run after each new release)
```

Both download the pinned terraform into `.cache/tools`, use the pinned golangci-lint from `.tools/bin` for providers
without a custom linter, keep macOS awake with `caffeinate`, and log to `.cache/full.log` / `.cache/update.log`.
`ARGS` passes extra flags, e.g. `make full ARGS="-p azuread"` or `make update ARGS="--since 2026-01-01"`. Go
toolchains for each release's `.go-version` are fetched automatically. Export a `GITHUB_TOKEN` (`gh auth token`)
to avoid the unauthenticated releases API rate limit. When it finishes, commit `data/` and push; the push starts
a Pages run that publishes the new data.

For a rough budget on an M1 Ultra: download, binary, startup, schema, validate and source take a few seconds per release;
a clean build and a cold lint of azurerm take several minutes each, so a full run over ~100 releases is an
overnight job. The run is resumable: rerunning `make update` continues with whatever has no results yet, and
`--retry` redoes stages that failed.

## Hosting on GitHub Pages

`.github/workflows/pages.yaml` profiles new releases every Friday, on demand, and whenever `data/` or the report
code is pushed to `main`, then publishes the report with GitHub Pages. The results live in `data/<provider>/*.json`
on the default branch, so each run only profiles releases without results, downloads only those releases' zips
(the binaries never enter the repository), commits the new json back and deploys the rendered `reports/`. Enable
Pages with "Source: GitHub Actions" and the site appears at `https://<owner>.github.io/<repo>/`. The workflow only
runs the cheap stages (download, binary, startup, schema, validate, source); build, test, lint and pr-check numbers exist for
a release once it has been profiled locally and pushed. Absolute timings from shared runners are noisier than local
ones; the trends still hold.

## Cache layout

```
.cache/<provider>/
  releases.json          release list from the github api
  binaries/<version>/    release zips per platform (~100MB per azurerm release, ~300MB per aws release); binaries are
                         extracted into <platform>/ while a release's stages run
  src/                   blobless partial clone, checked out at whichever tag was profiled last
  results/<version>.json everything recorded for that release
  schema/<version>/      terraform working dir, dev_overrides config, wrapper, gzipped schema json
  gocache/ golangci-cache/  isolated build and lint caches for the sampled stages
```
