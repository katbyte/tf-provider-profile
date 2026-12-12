package report

import (
	"slices"
	"strings"

	"github.com/katbyte/tf-provider-profile/lib/results"
)

const providerAWS = "aws"

var azureProviders = []string{"azurerm", "azuread"}

// metricProviders says which providers a shared metric applies to, for the ones that only mean something for some:
// for every other provider they are left out of the report rather than charted as a flat zero. A key ending in "."
// covers every metric under it; a metric not listed applies to every provider. The source stage reads each
// provider's own conventions, so these follow what it can see in each tree:
//
//   - preflight is an azurerm helper, and the per-resource folder layout an azurerm layout
//   - the azure sdk families (go-azure-sdk, kermit, giovanni, track1, go-autorest) are azurerm and azuread's; aws has
//     its own (aws-sdk-go v1 and v2), with the same countdown metrics defined for it in awsDefs
//   - identity and deprecation are read from azure code; for aws identity coverage comes from the schema stage,
//     which is exact for every provider
var metricProviders = map[string][]string{
	"source.preflight_resource_files":        {"azurerm"},
	"source.services_fully_preflight":        {"azurerm"},
	"source.layout_":                         {"azurerm"},
	"source.files_importing_":                azureProviders,
	"source.resource_files_legacy_sdk":       azureProviders,
	"source.resource_files_both_sdk":         azureProviders,
	"source.resource_files_go_azure_sdk":     azureProviders,
	"source.resource_files_no_sdk":           azureProviders,
	"source.sdk_remaining":                   azureProviders,
	"source.sdk_remaining_pct":               azureProviders,
	"source.services_using_legacy":           azureProviders,
	"source.services_using_kermit":           azureProviders,
	"source.services_using_giovanni":         azureProviders,
	"source.services_using_track1":           azureProviders,
	"source.services_fully_go_azure_sdk":     azureProviders,
	"source.services_fully_go_azure_sdk_pct": azureProviders,
	"source.identity_resource_files":         azureProviders,
	"source.services_fully_identity":         azureProviders,
	"source.deprecated_resource_files":       azureProviders,
}

// appliesTo reports whether a shared metric is part of a provider's report.
func appliesTo(key, provider string) bool {
	if ps, ok := metricProviders[key]; ok {
		return slices.Contains(ps, provider)
	}
	for prefix, ps := range metricProviders {
		if strings.HasSuffix(prefix, ".") && strings.HasPrefix(key, prefix) {
			return slices.Contains(ps, provider)
		}
	}
	return true
}

// providerLabels renames or re-describes shared metrics for a provider whose terms or numbers differ: {label,
// description}, either left empty keeping the shared one. The data underneath is the same field; for aws "typed" is the plugin framework
// and "untyped" the plugin sdk, the newer and the older way of writing a resource there.
var providerLabels = map[string]map[string][2]string{
	providerAWS: {
		"source.typed_resources":              {"Framework resources", "resources on terraform-plugin-framework (@FrameworkResource)"},
		"source.untyped_resources":            {"Plugin SDK resources", "resources on terraform-plugin-sdk v2 (@SDKResource)"},
		"source.typed_data_sources":           {"Framework data sources", "data sources on terraform-plugin-framework (@FrameworkDataSource)"},
		"source.untyped_data_sources":         {"Plugin SDK data sources", "data sources on terraform-plugin-sdk v2 (@SDKDataSource)"},
		"source.typed_resource_pct":           {"Framework resources share", "framework / all resources"},
		"source.typed_data_source_pct":        {"Framework data sources share", "framework / all data sources"},
		"source.typed_pct":                    {"Framework share (resources + data sources)", "framework / all resources and data sources"},
		"source.services_fully_typed":         {"Services fully on framework", "services with no plugin sdk resource or data source left"},
		"source.services_fully_typed_pct":     {"Services fully on framework share", "services fully on framework / services with resources"},
		"source.services_fully_untyped":       {"Services fully on plugin SDK", "services with no framework resource or data source yet"},
		"source.services_using_framework":     {"Services using plugin-framework", "services with any resource, data source, list resource, ephemeral or action on terraform-plugin-framework"},
		"source.resource_files_total":         {"Resource files", "files declaring a resource or data source (@SDKResource, @FrameworkResource, @SDKDataSource, @FrameworkDataSource)"},
		"source.resource_files_without_tests": {"Resources without a test file", "files declaring a resource or data source with no <file>_test.go beside them"},
		// from v6.27.0 to v6.66.0 aws's make test gives itself a GOCACHE inside its own scratch directory on macOS, so
		// the split between the two moves for those releases while their sum, the disk footprint, stays comparable
		"test.gocache_bytes":  {"", "GOCACHE after the unit test run, emptied before it; near zero from v6.27.0 to v6.66.0, where aws's make test keeps its own cache inside its scratch directory on macOS and it is counted as scratch (sampled)"},
		"test.tmp_peak_bytes": {"", "peak scratch disk of the unit test run; from v6.27.0 to v6.66.0 this includes the build cache, which aws's make test keeps there on macOS, so compare releases on the disk footprint (sampled)"},
	},
}

// awsDefs are the metrics only aws has: its sdk migration (aws-sdk-go v1 to v2, finished in v6.0.0), transparent
// tagging, and list resources by implementation. The sdk countdown keys are the same as azure's so the views that
// chart one chart the other.
func awsDefs() []def {
	so := func(get func(x *results.SourceResult) (float64, bool)) func(r *results.Result) (float64, bool) {
		return func(r *results.Result) (float64, bool) {
			if r.Source == nil || r.Source.SDKByKind == nil {
				return 0, false
			}
			return get(r.Source)
		}
	}
	files := func(x *results.SourceResult, classes ...string) int {
		n := 0
		for _, k := range []string{"resource", "data_source"} {
			for _, c := range classes {
				n += x.SDKByKind[k][c]
			}
		}
		return n
	}
	ann := func(name string) func(r *results.Result) (float64, bool) {
		return func(r *results.Result) (float64, bool) {
			if r.Source == nil || r.Source.Annotations == nil {
				return 0, false
			}
			return float64(r.Source.Annotations[name]), true
		}
	}
	return []def{
		{"source.sdk_remaining", "Resources left on aws-sdk-go v1", "files", "deps", "resource and data source files still importing aws-sdk-go v1, mixed files included; reached zero in v6.0.0", so(func(x *results.SourceResult) (float64, bool) {
			return float64(files(x, "aws_sdk_go_v1", "both")), true
		})},
		{"source.sdk_remaining_pct", "Resources left on aws-sdk-go v1 share", "pct", "deps", "share of the resource and data source files importing an aws sdk that still import v1", so(func(x *results.SourceResult) (float64, bool) {
			t := files(x, "aws_sdk_go_v1", "both", "aws_sdk_go_v2")
			if t == 0 {
				return 0, false
			}
			return 100 * float64(files(x, "aws_sdk_go_v1", "both")) / float64(t), true
		})},
		{"source.services_using_legacy", "Services left on aws-sdk-go v1", "packages", "deps", "services with at least one resource or data source file still importing aws-sdk-go v1", so(func(x *results.SourceResult) (float64, bool) {
			return float64(x.ServicesUsingSDK["aws_sdk_go_v1"]), true
		})},
		{"source.services_fully_go_azure_sdk", "Services fully on aws-sdk-go-v2", "packages", "resources", "services with no resource or data source file importing aws-sdk-go v1", so(func(x *results.SourceResult) (float64, bool) {
			return float64(x.ServicesWithResources - x.ServicesUsingSDK["aws_sdk_go_v1"]), x.ServicesWithResources > 0
		})},
		{"source.services_fully_go_azure_sdk_pct", "Services fully on aws-sdk-go-v2 share", "pct", "resources", "services fully on aws-sdk-go-v2 / services with resources", so(func(x *results.SourceResult) (float64, bool) {
			if x.ServicesWithResources == 0 {
				return 0, false
			}
			return 100 * float64(x.ServicesWithResources-x.ServicesUsingSDK["aws_sdk_go_v1"]) / float64(x.ServicesWithResources), true
		})},
		{"source.tagged_resources", "Resources with transparent tagging", "resources", "resources", "resources annotated @Tags: tags and tags_all handled by the provider's tagging interceptor rather than by each resource", ann("resource.Tags")},
		{"source.tagged_resources_pct", "Transparent tagging share", "pct", "resources", "resources with transparent tagging / all resources", func(r *results.Result) (float64, bool) {
			x := r.Source
			if x == nil || x.Annotations == nil {
				return 0, false
			}
			all := x.TypedResources + x.UntypedResources
			if all == 0 {
				return 0, false
			}
			return 100 * float64(x.Annotations["resource.Tags"]) / float64(all), true
		}},
		{"source.list_framework", "List resources on framework", "resources", "resources", "list resources on terraform-plugin-framework (@FrameworkListResource)", ann("list.FrameworkListResource")},
		{"source.list_sdk", "List resources on plugin SDK", "resources", "resources", "list resources wrapping a plugin sdk resource (@SDKListResource)", ann("list.SDKListResource")},
		{"source.region_annotated", "Resources with a region exception", "resources", "resources", "resources annotated @Region: global ones, or ones that opt out of the per-resource region added in v6", ann("resource.Region")},
	}
}
