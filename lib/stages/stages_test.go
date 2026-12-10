package stages

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/katbyte/tf-provider-profile/lib/results"
)

func TestNormaliseSection(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		".text": "text", "__text": "text", ".gopclntab": "pclntab", "__gopclntab": "pclntab",
		".rdata": "rodata", "__rodata": "rodata", ".go.buildinfo": "buildinfo", "__go_buildinfo": "buildinfo",
		".debug_info": "debug", ".zdebug_line": "debug", "__got": "other", ".symtab": "symtab",
	}
	for in, want := range cases {
		if got := normaliseSection(in); got != want {
			t.Errorf("normaliseSection(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseChangelog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	changelog := `## 5.4.0 (September 03, 2026)

FEATURES:

* **New Resource**: ` + "`azurerm_a`" + ` ([#1](x))
* **New Data Source**: ` + "`azurerm_b`" + ` ([#2](x))

BUG FIXES:

* ` + "`azurerm_c`" + ` - fix thing ([#3](x))

## 5.3.0 (August 27, 2026)

FEATURES:

* older entry
`
	if err := os.WriteFile(filepath.Join(dir, "CHANGELOG.md"), []byte(changelog), 0o600); err != nil {
		t.Fatal(err)
	}
	sr := &results.SourceResult{ChangelogEntries: map[string]int{}}
	parseChangelog(dir, "v5.4.0", sr)
	if sr.ChangelogEntries["features"] != 2 || sr.ChangelogEntries["bug_fixes"] != 1 || sr.ChangelogEntries["total"] != 3 {
		t.Errorf("unexpected changelog counts: %v", sr.ChangelogEntries)
	}
}

func TestParseSchema(t *testing.T) {
	t.Parallel()
	js := `{"provider_schemas":{"registry.terraform.io/hashicorp/azurerm":{
		"provider":{"block":{"attributes":{"a":{},"b":{}}}},
		"resource_schemas":{"azurerm_x":{"block":{"attributes":{"id":{},"old":{"deprecated":true}},"block_types":{"inner":{"block":{"attributes":{"c":{}},"block_types":{"deeper":{"block":{"attributes":{"d":{}}}}}}}}}}},
		"data_source_schemas":{"azurerm_y":{"block":{"attributes":{"id":{}}}}},
		"functions":{"f":{}}
	}}}`
	sr, err := parseSchema([]byte(js), "hashicorp/azurerm")
	if err != nil {
		t.Fatal(err)
	}
	if sr.Resources != 1 || sr.DataSources != 1 || sr.Functions != 1 || sr.ProviderAttributes != 2 {
		t.Errorf("counts: %+v", sr)
	}
	if sr.Attributes != 5 || sr.Blocks != 2 || sr.DeprecatedAttrs != 1 || sr.MaxDepth != 3 {
		t.Errorf("walk: attrs=%d blocks=%d deprecated=%d depth=%d", sr.Attributes, sr.Blocks, sr.DeprecatedAttrs, sr.MaxDepth)
	}
	if _, err := parseSchema([]byte(js), "hashicorp/aws"); err == nil {
		t.Error("expected error for missing provider")
	}
}

func TestCountLines(t *testing.T) {
	t.Parallel()
	total, code := countLines([]byte("package x\n\n// comment\nfunc f() {}\n"))
	if total != 4 || code != 2 {
		t.Errorf("countLines = %d, %d; want 4, 2", total, code)
	}
}

// one service still in the flat layout and one moved to per-resource folders must count the same way: a foldered
// resource is one resource however many files it is split over, with its sdk imports and preflight wiring merged.
func TestWalkTreeLayouts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const pkgThing = "package thing\n"
	typed := "\n\nfunc (r TypedThingResource) ResourceType() string {\n\treturn \"x\"\n}\n\nfunc (r TypedThingResource) Create() sdk.ResourceFunc {\n\treturn sdk.ResourceFunc{}\n}\n\nfunc (r TypedThingResource) Read() sdk.ResourceFunc {\n\treturn sdk.ResourceFunc{}\n}\n"
	files := map[string]string{
		// flat: an untyped resource on kermit beside a nested-block helper, with a test
		"internal/services/flat/thing_resource.go":      "package flat\n\nimport \"github.com/jackofallops/kermit/sdk/x\"\n\nfunc resourceThing() *pluginsdk.Resource {\n}\n\nfunc thingBlockResource() *pluginsdk.Resource {\n",
		"internal/services/flat/thing_resource_test.go": "package flat\n",
		// a typed data source with the assertion and no test
		"internal/services/flat/thing_data_source.go": "package flat\n\nvar _ sdk.DataSource = ThingDataSource{}\n",
		// a typed resource that never declared the assertion, with a helper that is not a resource of its own and a test
		// named after the resource alone
		"internal/services/flat/typedthing_resource.go": "package flat" + typed + "\nfunc typedThingBlockResource() *pluginsdk.Resource {\n",
		"internal/services/flat/typedthing_test.go":     "package flat\n",
		// an untyped data source whose constructor follows no naming convention: the file name decides
		"internal/services/flat/exported_data_source.go": "package flat\n\nfunc ExportedThing() *pluginsdk.Resource {\n",
		// a state migration in a sub-package is not a resource whatever its file is called
		"internal/services/flat/migration/thing_resource.go": "package migration\n\nfunc ResourceThingV0() *pluginsdk.Resource {\n",

		// foldered: an untyped resource whose sdk import and preflight wiring sit in r_create.go and whose r_read.go
		// holds a nested-block helper that is not a resource, an untyped data source without a test, and a list
		"internal/services/moved/resources/thing/resource.go":      "package thing\n\nfunc RegisterResource() *pluginsdk.Resource {\n\treturn &pluginsdk.Resource{\n\t\tIdentity: &schema.ResourceIdentity{},\n",
		"internal/services/moved/resources/thing/r_create.go":      "package thing\n\nimport (\n\t\"github.com/hashicorp/go-azure-sdk/resource-manager/x/2025-01-01/things\"\n\t\"github.com/hashicorp/terraform-provider-azurerm/internal/preflight\"\n)\n",
		"internal/services/moved/resources/thing/r_read.go":        "package thing\n\nfunc resourceThingDiskSchema() *pluginsdk.Resource {\n",
		"internal/services/moved/resources/thing/resource_test.go": pkgThing,
		"internal/services/moved/resources/thing/data_source.go":   "package thing\n\nfunc RegisterDataSource() *pluginsdk.Resource {\n",
		"internal/services/moved/resources/thing/list.go":          "package thing\n\nvar _ sdk.FrameworkListWrappedResource = &ListResource{}\n",
		// a typed resource and a child resource whose tests were consolidated into the parent's folder, the first under
		// its own name and the second under its name less the folder's; the child's data source has none there
		"internal/services/moved/resources/other/resource.go":            "package other\n\nvar _ sdk.ResourceWithUpdate = Resource{}\n",
		"internal/services/moved/resources/other/r_models.go":            "package other\n",
		"internal/services/moved/resources/thing/other_test.go":          pkgThing,
		"internal/services/moved/resources/thing_child/resource.go":      "package thing_child\n\nfunc RegisterResource() *pluginsdk.Resource {\n",
		"internal/services/moved/resources/thing_child/data_source.go":   "package thing_child\n\nfunc RegisterDataSource() *pluginsdk.Resource {\n",
		"internal/services/moved/resources/thing/child_test.go":          pkgThing,
		"internal/services/moved/resources/thing/child_list_gen_test.go": pkgThing,
		"internal/services/moved/actions/poke/action.go":                 "package poke\n\nvar _ sdk.Action = Action{}\n",
		"internal/services/moved/registration.go":                        "package moved\n",
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sr := &results.SourceResult{}
	if err := walkTree(dir, sr); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{
		"typed_resources": sr.TypedResources, "untyped_resources": sr.UntypedResources,
		"typed_data_sources": sr.TypedDataSources, "untyped_data_sources": sr.UntypedDataSources,
		"resource_files_total": sr.ResourceFilesTotal, "resource_files_foldered": sr.ResourceFilesFoldered,
		"resource_packages": sr.ResourcePackages, "services_fully_foldered": sr.ServicesFullyFoldered,
		"without_tests": sr.ResourceFilesWithoutTests, "identity": sr.IdentityResourceFiles, "preflight": sr.PreflightResourceFiles,
		"go_azure_sdk": sr.ResourceFilesGoAzureSDK, "legacy_sdk": sr.ResourceFilesLegacySDK, "no_sdk": sr.ResourceFilesNoSDK,
		"lists": sr.SDKByKind["list"][sdkNone], "actions": sr.SDKByKind["action"][sdkNone],
		"services": sr.ServicesWithResources, "files_importing_go_azure_sdk": sr.FilesImportingGoAzureSDK,
	}
	want := map[string]int{
		"typed_resources": 2, "untyped_resources": 3,
		"typed_data_sources": 1, "untyped_data_sources": 3,
		"resource_files_total": 9, "resource_files_foldered": 5,
		"resource_packages": 4, "services_fully_foldered": 1,
		"without_tests": 4, "identity": 1, "preflight": 1,
		"go_azure_sdk": 1, "legacy_sdk": 1, "no_sdk": 7,
		"lists": 1, "actions": 1,
		"services": 2, "files_importing_go_azure_sdk": 1,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %d, want %d", k, got[k], w)
		}
	}
}

// the incremental rebuild edits a resource of the biggest service, whichever layout that service is in.
func TestIncrementalProbe(t *testing.T) {
	t.Parallel()
	write := func(dir string, files map[string]string) {
		for name, body := range files {
			p := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	big := "\n// " + string(make([]byte, 4096)) + "\n"

	flat := t.TempDir()
	write(flat, map[string]string{
		"internal/services/small/a_resource.go": "package small\n\nfunc resourceA() *pluginsdk.Resource {\n",
		"internal/services/big/z_resource.go":   "package big\n\nfunc resourceZ() *pluginsdk.Resource {\n" + big,
		"internal/services/big/b_resource.go":   "package big\n\nvar _ sdk.Resource = B{}\n",
		"internal/services/big/a_helpers.go":    "package big\n",
		"internal/services/big/client/a.go":     "package client\n\nfunc resourceNotOne() *pluginsdk.Resource {\n",
	})
	if got, want := filepath.ToSlash(incrementalProbe(flat)), "internal/services/big/b_resource.go"; got != want {
		t.Errorf("flat probe = %q, want %q", got, want)
	}

	foldered := t.TempDir()
	write(foldered, map[string]string{
		"internal/services/small/a_resource.go":            "package small\n\nfunc resourceA() *pluginsdk.Resource {\n",
		"internal/services/big/resources/z/resource.go":    "package z\n\nfunc RegisterResource() *pluginsdk.Resource {\n",
		"internal/services/big/resources/z/r_create.go":    "package z\n" + big,
		"internal/services/big/resources/b/resource.go":    "package b\n\nvar _ sdk.Resource = Resource{}\n",
		"internal/services/big/resources/b/r_schema.go":    "package b\n",
		"internal/services/big/resources/a/data_source.go": "package a\n\nfunc RegisterDataSource() *pluginsdk.Resource {\n",
	})
	if got, want := filepath.ToSlash(incrementalProbe(foldered)), "internal/services/big/resources/b/resource.go"; got != want {
		t.Errorf("foldered probe = %q, want %q", got, want)
	}

	if got := incrementalProbe(t.TempDir()); got != "" {
		t.Errorf("probe of an empty tree = %q, want none", got)
	}
}
