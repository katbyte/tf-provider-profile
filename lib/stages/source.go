package stages

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/katbyte/tf-provider-profile/lib/results"
)

var (
	reTypedResource   = typedAssertion("Resource")
	reTypedDataSource = typedAssertion("DataSource")
	// an untyped resource or data source is a constructor returning the plugin-sdk resource. In the flat layout the
	// file name says which of the two it is (foo_resource.go, foo_data_source.go), whatever the constructor is called:
	// names are no guide, resourceArmConsumptionBudgetSubscriptionDataSource() is a data source and
	// resourceLogAnalyticsDataSourceWindowsEvent() a resource. Only files outside that convention fall back to the
	// name: azurerm's resourceFoo()/dataSourceFoo() and azuread's fooResource()/fooDataSource(), where the lowercase
	// first letter keeps exported state-migration helpers (ResourceFooV0) out
	reConstructor    = regexp.MustCompile(`(?m)^func ([A-Za-z0-9_]+)\(\) \*(pluginsdk|schema)\.Resource \{`)
	reResourceName   = regexp.MustCompile(`^(resource[A-Za-z0-9]*|[a-z][A-Za-z0-9]*Resource)$`)
	reDataSourceName = regexp.MustCompile(`^(dataSource[A-Za-z0-9]*|[a-z][A-Za-z0-9]*DataSource)$`)
	// a typed resource or data source does not have to carry the interface assertion, and around thirty never did:
	// what it cannot do without is the methods, ResourceType() on both and Create() on a resource only
	reTypedMarker = regexp.MustCompile(`(?m)^func \([^)]*\) ResourceType\(\) string \{`)
	reTypedCreate = regexp.MustCompile(`(?m)^func \([^)]*\) Create\(\) sdk\.ResourceFunc \{`)
	reTypedRead   = regexp.MustCompile(`(?m)^func \([^)]*\) Read\(\) sdk\.ResourceFunc \{`)
	// test files that belong to the folder they sit in, as opposed to a test consolidated there from another resource
	reFolderTest = regexp.MustCompile(`^(resource|data_source|list|ephemeral|action|test_helpers)_`)
	// the per-resource folder layout (azurerm v5.10.0+) gives every untyped resource the same constructor name in a
	// package of its own; the looser patterns above would also pick up the nested-block helpers living beside it
	reFolderedResource = regexp.MustCompile(`(?m)^func RegisterResource\(\) \*(pluginsdk|schema)\.Resource \{`)
	reFolderedDataSrc  = regexp.MustCompile(`(?m)^func RegisterDataSource\(\) \*(pluginsdk|schema)\.Resource \{`)
	reTestFunc         = regexp.MustCompile(`(?m)^func Test[A-Za-z0-9_]*\(`)
	reAccTestFunc      = regexp.MustCompile(`(?m)^func TestAcc[A-Za-z0-9_]*\(`)
	reTypedList        = typedAssertion("FrameworkListWrappedResource")
	reTypedAction      = typedAssertion("Action")
	reTypedEphemeral   = typedAssertion("EphemeralResource")
	reIdentity         = regexp.MustCompile(`Identity:\s*&(schema|pluginsdk)\.ResourceIdentity\{|` + assertionPattern("ResourceWithIdentity"))
	// resources wired into the preflight validation helper, which checks a deployment with ARM during plan
	rePreflight       = regexp.MustCompile(`"[^"]+/internal/preflight"`)
	reImportLegacySDK = regexp.MustCompile(`"github\.com/Azure/azure-sdk-for-go/`)
	reImportKermit    = regexp.MustCompile(`"github\.com/[a-z0-9-]+/kermit/`)
	reImportGiovanni  = regexp.MustCompile(`"github\.com/[a-z0-9-]+/giovanni/`)
	reImportAutorest  = regexp.MustCompile(`"github\.com/Azure/go-autorest/`)
	// only the generated service packages count as migrated: the sdk/ subtree is base helpers (pollers, auth,
	// odata) that a file still calling a legacy client for every operation can import on its own
	reImportGoAzure = regexp.MustCompile(`"github\.com/hashicorp/go-azure-sdk/(resource-manager|data-plane|microsoft-graph)/`)
	// resource-level deprecation: the untyped DeprecationMessage field or a typed sdk.ResourceWithDeprecation* assertion
	reDeprecation   = regexp.MustCompile(`(?m)^\s*DeprecationMessage:|` + assertionPattern("(?:Resource|DataSource)WithDeprecation"))
	reNolint        = regexp.MustCompile(`//\s*nolint`)
	reTodo          = regexp.MustCompile(`(?i)\b(TODO|FIXME)\b`)
	reShortStat     = regexp.MustCompile(`(\d+) files? changed(?:, (\d+) insertions?\(\+\))?(?:, (\d+) deletions?\(-\))?`)
	reChangelogHead = regexp.MustCompile(`^## v?(\S+)`)
	reChangelogSect = regexp.MustCompile(`^([A-Z][A-Z /&]+):\s*$`)
)

// the directory under a service package that holds one package per resource in the per-resource folder layout
const layoutResourcesDir = "resources"

// the kinds a provider declares, as they key SourceResult.SDKByKind
const (
	kindResource   = "resource"
	kindDataSource = "data_source"
	kindList       = "list"
	kindAction     = "action"
	kindEphemeral  = "ephemeral"
)

// sdk family ids: the per-file class picks exactly one of these, while sdk_usage tallies each family a file imports
const (
	sdkGoAzure  = "go_azure_sdk"
	sdkKermit   = "kermit"
	sdkGiovanni = "giovanni"
	sdkTrack1   = "track1"
	sdkBoth     = "both"
	sdkNone     = "none"
)

// assertionPattern matches the interface assertion that marks a typed resource, data source, list, action or
// ephemeral. Both forms count: standalone (`var _ sdk.Resource = X{}`) and an entry in a grouped var block, where
// gofmt indents each line and aligns the equals signs, which an anchored `^var _` misses entirely.
func assertionPattern(iface string) string {
	return `(?m)^[ \t]*(?:var[ \t]+)?_[ \t]+sdk\.` + iface + `[ \t]*= `
}

func typedAssertion(iface string) *regexp.Regexp {
	return regexp.MustCompile(assertionPattern(iface + `(?:With[A-Za-z]+)?`))
}

// checkoutTag checks the source clone out at the release tag, fetching if the tag is unknown.
func (r *Runner) checkoutTag(ctx context.Context, version string) (string, error) {
	src := r.P.SrcDir()
	if _, err := os.Stat(filepath.Join(src, ".git")); err != nil {
		return "", fmt.Errorf("source clone missing at %s (run `tfpp clone`): %w", src, err)
	}
	if _, err := runCmd(ctx, src, nil, "git", "rev-parse", "--verify", "--quiet", version+"^{commit}"); err != nil {
		if _, err := runCmd(ctx, src, nil, "git", "fetch", "--quiet", "--tags", "origin"); err != nil {
			return "", err
		}
	}
	if _, err := runCmd(ctx, src, nil, "git", "checkout", "--quiet", "--force", version); err != nil {
		return "", err
	}
	// --force only restores tracked files: whatever an interrupted checkout left behind (a full disk, a kill) stays
	// untracked and is then built and counted as if it belonged to this tag, so sweep the tree as well
	if _, err := runCmd(ctx, src, nil, "git", "clean", "--quiet", "-xfd"); err != nil {
		return "", err
	}
	out, err := runCmd(ctx, src, nil, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// sourceStage counts what is in the tree at the release tag plus what changed since the previous release.
func (r *Runner) sourceStage(ctx context.Context, res *results.Result) (string, error) {
	commit, err := r.checkoutTag(ctx, res.Version)
	if err != nil {
		return "", err
	}
	src := r.P.SrcDir()
	sr := &results.SourceResult{Commit: commit, ChangelogEntries: map[string]int{}}

	if err := walkTreeWith(src, sr, classifierFor(r.P, src, sr)); err != nil {
		return "", err
	}
	if err := parseGoMod(src, sr); err != nil {
		return "", err
	}
	countDocs(src, sr)
	sr.Services = countDirs(filepath.Join(src, "internal", "services"))
	if sr.Services == 0 {
		sr.Services = countDirs(filepath.Join(src, "internal", "service")) // aws layout
	}
	if b, err := os.ReadFile(filepath.Join(src, ".go-version")); err == nil {
		sr.GoVersionFile = strings.TrimSpace(string(b))
	}
	parseChangelog(src, res.Version, sr)
	if out, err := runCmd(ctx, src, nil, "git", "log", "-1", "--format=%cI", res.Version); err == nil {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(out)); err == nil {
			sr.TagDate = t.UTC()
			sr.ReleaseLagHours = res.Date.Sub(t).Hours()
		}
	}

	if prev, ok := r.prevRelease(res.Version); ok {
		sr.PrevVersion = prev.Version
		sr.DaysSincePrev = res.Date.Sub(prev.Date).Hours() / 24
		if err := r.gitStats(ctx, prev.Version, res.Version, sr); err != nil {
			return "", err
		}
	}

	res.Source = sr
	return fmt.Sprintf("go %s loc (%s test) vendor %s svcs %d typed %d/%d untyped %d/%d docs r=%d d=%d commits %d",
		humanCount(sr.GoLines), humanCount(sr.GoTestLines), humanCount(sr.VendorGoLines), sr.Services,
		sr.TypedResources, sr.TypedDataSources, sr.UntypedResources, sr.UntypedDataSources,
		sr.DocsResources, sr.DocsDataSources, sr.Commits), nil
}

func humanCount(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return strconv.Itoa(n)
}

func countDirs(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			n++
		}
	}
	return n
}

func countFiles(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			n++
		}
	}
	return n
}

// countDocs handles both doc layouts: website/docs/{r,d,...} (azurerm) and docs/{resources,data-sources,...} (azuread
// and framework-generated providers).
func countDocs(src string, sr *results.SourceResult) {
	docs := filepath.Join(src, "website", "docs")
	if _, err := os.Stat(docs); err != nil {
		docs = filepath.Join(src, "docs")
	}
	first := func(names ...string) int {
		for _, n := range names {
			if c := countFiles(filepath.Join(docs, n)); c > 0 {
				return c
			}
		}
		return 0
	}
	sr.DocsResources = first("r", "resources")
	sr.DocsDataSources = first("d", "data-sources")
	sr.DocsEphemeral = first("ephemeral-resources", "e")
	sr.DocsListResources = first("list-resources")
	sr.DocsActions = first("actions")
	sr.DocsFunctions = first("functions")
	sr.DocsGuides = first("guides")
}

// serviceUnit is what one resource, data source, list, action or ephemeral declares and imports. In the flat layout
// that is a single file (internal/services/<svc>/foo_resource.go), so every file is its own unit. In the per-resource
// folder layout azurerm moved to from v5.10.0 the same resource is spread over resource.go and r_*.go in a package of
// its own, where the registration, the sdk imports and the preflight wiring each sit in a different file, so the files
// are merged into one unit before anything is classified.
type serviceUnit struct {
	path     string // the file standing for the unit
	svc      string // the directory right under internal/services (or internal/service)
	foldered bool
	direct   bool // a file of the service package itself rather than of a sub-package (migration, client, helpers)

	typedRes, typedDS, list, action, ephemeral bool
	untypedRes, untypedDS                      int
	// what typedRes and typedDS are resolved from once every file of the unit has been read
	assertRes, assertDS, typedMarker, typedCreate, typedRead bool
	track1, kermit, giovanni, modern                         bool
	identity, preflight, deprecated                          bool
}

// folderedUnit maps a service file to the file standing for its unit, and reports whether it sits in the per-resource
// folder layout: internal/services/<svc>/resources/<name>/{resource.go,r_*.go} is one resource and
// internal/services/<svc>/actions/<name>/action*.go one action. Everything else in those folders (data_source.go,
// list.go, ephemeral.go, helpers) is a unit by itself, the same as every file of the flat layout.
func folderedUnit(rel string) (string, bool) {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 6 || (parts[3] != layoutResourcesDir && parts[3] != "actions") {
		return rel, false
	}
	switch {
	case strings.HasPrefix(parts[5], "r_"):
		parts[5] = "resource.go"
	case strings.HasPrefix(parts[5], "action_"):
		parts[5] = "action.go"
	}
	return filepath.Join(parts...), true
}

func (u *serviceUnit) add(b []byte) {
	if u.foldered {
		u.untypedRes += len(reFolderedResource.FindAllIndex(b, -1))
		u.untypedDS += len(reFolderedDataSrc.FindAllIndex(b, -1))
	} else {
		// one per file at most: the nested-block helpers beside a constructor return the same type
		res, ds := untypedKinds(filepath.Base(u.path), u.direct, b)
		u.untypedRes, u.untypedDS = max(u.untypedRes, res), max(u.untypedDS, ds)
	}
	u.assertRes = u.assertRes || reTypedResource.Match(b)
	u.assertDS = u.assertDS || reTypedDataSource.Match(b)
	u.typedMarker = u.typedMarker || reTypedMarker.Match(b)
	u.typedCreate = u.typedCreate || reTypedCreate.Match(b)
	u.typedRead = u.typedRead || reTypedRead.Match(b)
	u.list = u.list || reTypedList.Match(b)
	u.action = u.action || reTypedAction.Match(b)
	u.ephemeral = u.ephemeral || reTypedEphemeral.Match(b)
	u.track1 = u.track1 || reImportLegacySDK.Match(b)
	u.kermit = u.kermit || reImportKermit.Match(b)
	u.giovanni = u.giovanni || reImportGiovanni.Match(b)
	u.modern = u.modern || reImportGoAzure.Match(b)
	u.identity = u.identity || reIdentity.Match(b)
	u.preflight = u.preflight || rePreflight.Match(b)
	u.deprecated = u.deprecated || reDeprecation.Match(b)
}

// untypedKinds reports whether a flat-layout file declares an untyped resource and whether it declares an untyped
// data source, as 0 or 1 each. The file name only decides for files of the service package itself: a sub-package
// reuses the names for other things (azuread keeps state migrations in migrations/foo_resource.go).
func untypedKinds(base string, direct bool, b []byte) (res, ds int) {
	ctors := reConstructor.FindAllSubmatch(b, -1)
	switch {
	case len(ctors) == 0:
	case direct && strings.HasSuffix(base, "_data_source.go"):
		ds = 1
	case direct && strings.HasSuffix(base, "_resource.go"):
		res = 1
	default:
		for _, m := range ctors {
			switch {
			case reDataSourceName.Match(m[1]):
				ds = 1
			case reResourceName.Match(m[1]):
				res = 1
			}
		}
	}
	return res, ds
}

// resolve settles what the unit is once all of its files have been read. Typed wins over an untyped match in the same
// unit, which is then a nested-block helper of the typed resource.
func (u *serviceUnit) resolve() {
	u.typedRes = u.assertRes || (u.typedMarker && u.typedCreate)
	u.typedDS = u.assertDS || (u.typedMarker && u.typedRead && !u.typedRes)
	if u.typedRes {
		u.untypedRes = 0
	}
	if u.typedDS {
		u.untypedDS = 0
	}
}

// testIndex is every test file under the service packages, and the ones consolidated into another resource's folder.
type testIndex struct {
	files map[string]bool // paths relative to the checkout
	// per service: tests sitting in a per-resource folder under a name of their own rather than the folder's
	// (resource_test.go, data_source_test.go, ...), which is where upstream gathers the tests of several child
	// resources: resources/network_manager/ipam_pool_test.go covers the resource in resources/network_manager_ipam_pool/
	consolidated map[string][]consolidatedTest
}

type consolidatedTest struct {
	folder, stem string // the folder it sits in and its name without _test.go and the kind suffix
	dataSource   bool   // named *_data_source_test.go
}

func (t *testIndex) add(rel string) {
	rel = filepath.ToSlash(rel)
	t.files[rel] = true
	parts := strings.Split(rel, "/")
	if len(parts) != 6 || parts[3] != layoutResourcesDir || reFolderTest.MatchString(parts[5]) || strings.HasSuffix(parts[5], "_gen_test.go") {
		return
	}
	stem := strings.TrimSuffix(parts[5], "_test.go")
	ct := consolidatedTest{folder: parts[4]}
	if s, ok := strings.CutSuffix(stem, "_data_source"); ok {
		ct.stem, ct.dataSource = s, true
	} else {
		ct.stem = strings.TrimSuffix(stem, "_resource")
	}
	t.consolidated[parts[2]] = append(t.consolidated[parts[2]], ct)
}

// covers reports whether a resource or data source file has a test file: the sibling foo_test.go, for a flat resource
// also the test named after the resource alone (foo_resource.go with foo_test.go), and for a foldered one a test
// consolidated into another folder of the same service under the resource's name, or under that name less the folder's
// or the service's prefix.
func (t *testIndex) covers(rel string) bool {
	rel = filepath.ToSlash(rel)
	if t.files[strings.TrimSuffix(rel, ".go")+"_test.go"] {
		return true
	}
	if stem, ok := strings.CutSuffix(rel, "_resource.go"); ok && t.files[stem+"_test.go"] {
		return true
	}
	parts := strings.Split(rel, "/")
	if len(parts) != 6 || parts[3] != layoutResourcesDir {
		return false
	}
	svc, name, dataSource := parts[2], parts[4], parts[5] == "data_source.go"
	for _, ct := range t.consolidated[svc] {
		if ct.dataSource == dataSource && (name == ct.stem || name == ct.folder+"_"+ct.stem || name == svc+"_"+ct.stem) {
			return true
		}
	}
	return false
}

// walkTree counts files and go lines, separating vendor and tests, and greps the service packages for resource
// registration patterns.
// treeClassifier reads the service packages for what a provider declares: resources, data sources and the rest, the
// sdk they are written against, and per-service migration state. Everything else the walk counts (lines, files,
// tests, nolint, todos) is the same for every provider, but how a resource is declared is not: azurerm and azuread
// write constructors and typed sdk structs, aws annotates each one with a comment the code generator reads.
type treeClassifier interface {
	serviceFile(rel string, b []byte) // a non-test go file under internal/services or internal/service
	testFile(rel string)              // a test file there
	finish(sr *results.SourceResult)  // once the walk is done
}

// walkTree counts files and go lines, separating vendor and tests, and classifies the service packages the way
// azurerm and azuread declare resources.
func walkTree(src string, sr *results.SourceResult) error {
	return walkTreeWith(src, sr, newAzureClassifier(src, sr))
}

// walkTreeWith counts files and go lines, separating vendor and tests, and hands the service packages to c.
func walkTreeWith(src string, sr *results.SourceResult, c treeClassifier) error {
	if err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if d.IsDir() {
			if rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // vanished mid-walk; skip it
		}
		sr.TotalFiles++
		sr.TreeBytes += info.Size()
		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		vendor := strings.HasPrefix(rel, "vendor"+string(filepath.Separator))
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lines, code := countLines(b)
		if vendor {
			sr.VendorGoFiles++
			sr.VendorGoLines += lines
			return nil
		}

		sr.GoFiles++
		sr.GoLines += lines
		sr.GoCodeLines += code
		sr.NolintDirectives += len(reNolint.FindAllIndex(b, -1))
		sr.Todos += len(reTodo.FindAllIndex(b, -1))
		inServices := strings.HasPrefix(rel, filepath.Join("internal", "services")) || strings.HasPrefix(rel, filepath.Join("internal", "service"))
		if strings.HasSuffix(path, "_test.go") {
			if inServices {
				c.testFile(rel)
			}
			sr.GoTestFiles++
			sr.GoTestLines += lines
			sr.GoTestCodeLines += code
			sr.TestFuncs += len(reTestFunc.FindAllIndex(b, -1))
			sr.AccTestFuncs += len(reAccTestFunc.FindAllIndex(b, -1))
			return nil
		}

		if inServices {
			c.serviceFile(rel, b)
		}
		return nil
	}); err != nil {
		return err
	}
	c.finish(sr)
	return nil
}

// azureClassifier is how azurerm and azuread declare resources: untyped constructors returning a plugin-sdk resource,
// typed sdk structs, and from azurerm v5.10.0 one package per resource.
type azureClassifier struct {
	src              string
	sr               *results.SourceResult
	units            map[string]*serviceUnit
	resourcePackages map[string]bool
	tests            *testIndex
}

func newAzureClassifier(src string, sr *results.SourceResult) *azureClassifier {
	return &azureClassifier{
		src: src, sr: sr,
		units:            map[string]*serviceUnit{},
		resourcePackages: map[string]bool{},
		tests:            &testIndex{files: map[string]bool{}, consolidated: map[string][]consolidatedTest{}},
	}
}

func (a *azureClassifier) testFile(rel string) { a.tests.add(rel) }

func (a *azureClassifier) serviceFile(rel string, b []byte) {
	src, sr, units, resourcePackages := a.src, a.sr, a.units, a.resourcePackages
	key, foldered := folderedUnit(rel)
	u := units[key]
	if u == nil {
		u = &serviceUnit{path: filepath.Join(src, key), foldered: foldered}
		if parts := strings.Split(rel, string(filepath.Separator)); len(parts) > 2 {
			u.svc, u.direct = parts[2], len(parts) == 4
		}
		units[key] = u
	}
	if foldered {
		resourcePackages[filepath.Dir(rel)] = true
	}
	u.add(b)

	// these stay per file, which is what they have always counted: a resource split over several files in
	// the folder layout is several files importing the sdk
	if reImportLegacySDK.Match(b) {
		sr.FilesImportingLegacySDK++
	}
	if reImportKermit.Match(b) {
		sr.FilesImportingKermit++
	}
	if reImportGiovanni.Match(b) {
		sr.FilesImportingGiovanni++
	}
	if reImportAutorest.Match(b) {
		sr.FilesImportingAutorest++
	}
	if reImportGoAzure.Match(b) {
		sr.FilesImportingGoAzureSDK++
	}
}

func (a *azureClassifier) finish(sr *results.SourceResult) {
	units, resourcePackages, tests := a.units, a.resourcePackages, a.tests
	sr.ResourcePackages = len(resourcePackages)

	// per service package: whether any untyped, legacy-sdk or flat-layout resource remains
	type svcState struct {
		files, untyped, legacy, kermit, giovanni, track1, flat  int
		resources, typed, identity, preflight, lists, framework int
	}
	services := map[string]*svcState{}
	for key, u := range units {
		u.resolve()
		if u.typedRes {
			sr.TypedResources++
		}
		if u.typedDS {
			sr.TypedDataSources++
		}
		untyped := u.untypedRes + u.untypedDS
		sr.UntypedResources += u.untypedRes
		sr.UntypedDataSources += u.untypedDS
		legacy := u.track1 || u.kermit || u.giovanni
		// classes: go_azure_sdk | both (a legacy client and go-azure-sdk) | kermit | giovanni | track1 | none.
		// a unit on more than one legacy client is rare and lands in the first case that matches
		class := sdkNone
		switch {
		case legacy && u.modern:
			class = sdkBoth
		case u.kermit:
			class = sdkKermit
		case u.giovanni:
			class = sdkGiovanni
		case u.track1:
			class = sdkTrack1
		case u.modern:
			class = sdkGoAzure
		}
		isResourceFile := untyped > 0 || u.typedRes || u.typedDS
		if isResourceFile {
			sr.ResourceFilesTotal++
			if u.foldered {
				sr.ResourceFilesFoldered++
			}
			if !tests.covers(key) {
				sr.ResourceFilesWithoutTests++
			}
			if u.deprecated {
				sr.DeprecatedResourceFiles++
			}
			switch class {
			case sdkBoth:
				sr.ResourceFilesBothSDK++
			case sdkKermit, sdkGiovanni, sdkTrack1:
				sr.ResourceFilesLegacySDK++
			case sdkGoAzure:
				sr.ResourceFilesGoAzureSDK++
			default:
				sr.ResourceFilesNoSDK++
			}
			// the class above is one label per unit, so one part way through a migration lands in "both" and
			// disappears from the kermit and track1 counts. these tally each family separately, counting a mixed
			// unit under every family it imports, which is what "still using kermit" has to mean
			if sr.SDKUsage == nil {
				sr.SDKUsage = map[string]int{}
			}
			for fam, used := range map[string]bool{sdkGoAzure: u.modern, sdkKermit: u.kermit, sdkGiovanni: u.giovanni, sdkTrack1: u.track1} {
				if used {
					sr.SDKUsage[fam]++
				}
			}
		}
		kinds := map[string]bool{
			kindResource:   u.untypedRes > 0 || u.typedRes,
			kindDataSource: u.untypedDS > 0 || u.typedDS,
			kindList:       u.list,
			kindAction:     u.action,
			kindEphemeral:  u.ephemeral,
		}
		for kind, ok := range kinds {
			if !ok {
				continue
			}
			if sr.SDKByKind == nil {
				sr.SDKByKind = map[string]map[string]int{}
			}
			if sr.SDKByKind[kind] == nil {
				sr.SDKByKind[kind] = map[string]int{}
			}
			sr.SDKByKind[kind][class]++
		}
		identity, preflight := kinds[kindResource] && u.identity, kinds[kindResource] && u.preflight
		if identity {
			sr.IdentityResourceFiles++
		}
		if preflight {
			sr.PreflightResourceFiles++
		}
		// per-service tallies run here rather than in the resource-file branch above, because a list resource,
		// action or ephemeral declares its own interface and so never passes that branch's test
		framework := kinds[kindList] || kinds[kindAction] || kinds[kindEphemeral]
		if u.svc == "" || (!isResourceFile && !framework) {
			continue
		}
		st := services[u.svc]
		if st == nil {
			st = &svcState{}
			services[u.svc] = st
		}
		if isResourceFile {
			st.files++
			if untyped > 0 {
				st.untyped++
			}
			if !u.foldered {
				st.flat++
			}
			if legacy {
				st.legacy++
			}
			// per family and not exclusive, the same way the resource tallies work: a service counts as
			// using kermit even where the resource has already been half moved onto go-azure-sdk
			if u.kermit {
				st.kermit++
			}
			if u.giovanni {
				st.giovanni++
			}
			if u.track1 {
				st.track1++
			}
		}
		// a service is only "complete" for identity, preflight or list resources once every one of its
		// resources has one, which is the milestone worth counting
		if kinds[kindResource] {
			st.resources++
			if u.typedRes {
				st.typed++
			}
			if identity {
				st.identity++
			}
			if preflight {
				st.preflight++
			}
		}
		if kinds[kindList] {
			st.lists++
		}
		if framework {
			st.framework++
		}
	}
	sr.ServicesWithResources = len(services)
	for _, st := range services {
		if st.untyped == 0 {
			sr.ServicesFullyTyped++
		}
		if st.files > 0 && st.flat == 0 {
			sr.ServicesFullyFoldered++
		}
		if st.resources > 0 {
			if st.typed == 0 {
				sr.ServicesFullyUntyped++
			}
			if st.identity == st.resources {
				sr.ServicesFullyIdentity++
			}
			if st.preflight == st.resources {
				sr.ServicesFullyPreflight++
			}
			if st.lists >= st.resources {
				sr.ServicesFullyList++
			}
		}
		if st.framework > 0 {
			sr.ServicesUsingFramework++
		}
		if st.kermit > 0 {
			sr.ServicesUsingKermit++
		}
		if st.giovanni > 0 {
			sr.ServicesUsingGiovanni++
		}
		if st.track1 > 0 {
			sr.ServicesUsingTrack1++
		}
		if st.legacy == 0 {
			sr.ServicesFullyGoAzureSDK++
		}
	}
}

func countLines(b []byte) (total, code int) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		total++
		t := bytes.TrimSpace(sc.Bytes())
		if len(t) > 0 && !bytes.HasPrefix(t, []byte("//")) {
			code++
		}
	}
	return total, code
}

func parseGoMod(src string, sr *results.SourceResult) error {
	b, err := os.ReadFile(filepath.Join(src, "go.mod"))
	if err != nil {
		return fmt.Errorf("reading go.mod: %w", err)
	}
	inRequire := false
	for line := range strings.SplitSeq(string(b), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "go "):
			sr.GoDirective = strings.TrimSpace(strings.TrimPrefix(t, "go "))
		case strings.HasPrefix(t, "require ("):
			inRequire = true
		case inRequire && t == ")":
			inRequire = false
		case inRequire && t != "" && !strings.HasPrefix(t, "//"):
			if strings.Contains(t, "// indirect") {
				sr.IndirectDeps++
			} else {
				sr.DirectDeps++
			}
		case strings.HasPrefix(t, "require ") && !strings.Contains(t, "("):
			if strings.Contains(t, "// indirect") {
				sr.IndirectDeps++
			} else {
				sr.DirectDeps++
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(src, "go.sum")); err == nil {
		sr.GoSumLines = bytes.Count(b, []byte("\n"))
	}
	return nil
}

// parseChangelog counts bullets per section under the release's heading in CHANGELOG.md (or an archived
// CHANGELOG-vN.md).
func parseChangelog(src, version string, sr *results.SourceResult) {
	want := strings.TrimPrefix(version, "v")
	files, _ := filepath.Glob(filepath.Join(src, "CHANGELOG*.md"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		in := false
		section := ""
		for line := range strings.SplitSeq(string(b), "\n") {
			if m := reChangelogHead.FindStringSubmatch(line); m != nil {
				if in {
					return
				}
				in = m[1] == want
				continue
			}
			if !in {
				continue
			}
			if m := reChangelogSect.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
				section = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(m[1]), " ", "_"))
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(line), "* ") && section != "" {
				sr.ChangelogEntries[section]++
				sr.ChangelogEntries["total"]++
			}
		}
		if in {
			return
		}
	}
}

func (r *Runner) gitStats(ctx context.Context, prev, cur string, sr *results.SourceResult) error {
	src := r.P.SrcDir()
	rng := prev + ".." + cur

	out, err := runCmd(ctx, src, nil, "git", "rev-list", "--count", rng)
	if err != nil {
		return err
	}
	sr.Commits, _ = strconv.Atoi(strings.TrimSpace(out))

	out, err = runCmd(ctx, src, nil, "git", "log", "--format=%aN", rng)
	if err != nil {
		return err
	}
	authors := map[string]bool{}
	for a := range strings.SplitSeq(out, "\n") {
		if a = strings.TrimSpace(a); a != "" {
			authors[a] = true
		}
	}
	sr.Authors = len(authors)

	// exclude vendor and the changelog so the numbers describe provider changes rather than dependency churn
	out, err = runCmd(ctx, src, nil, "git", "diff", "--shortstat", prev, cur, "--", ".", ":(exclude)vendor", ":(exclude)CHANGELOG.md")
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return err
		}
		return err
	}
	if m := reShortStat.FindStringSubmatch(out); m != nil {
		sr.FilesChanged, _ = strconv.Atoi(m[1])
		sr.LinesAdded, _ = strconv.Atoi(m[2])
		sr.LinesRemoved, _ = strconv.Atoi(m[3])
	}
	return nil
}
