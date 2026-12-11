package stages

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/katbyte/tf-provider-profile/lib/results"
)

func TestWalkTreeAWS(t *testing.T) {
	t.Parallel()

	src := t.TempDir()
	files := map[string]string{ //nolint:gosec // G101: provider source fixtures; "IdentityAttribute" is not a credential
		// a plugin sdk resource on aws-sdk-go-v2 with tags and identity, and its test
		"internal/service/ec2/vpc.go": `package ec2

import "github.com/aws/aws-sdk-go-v2/service/ec2"

// @SDKResource("aws_vpc", name="VPC")
// @Tags(identifierAttribute="id")
// @IdentityAttribute("id")
// @Testing(existsType="x")
func resourceVPC() *schema.Resource {
	return nil
}

// helper comments are not declarations
// @NotAKind
func helper() {}
`,
		"internal/service/ec2/vpc_test.go": "package ec2_test\n",
		// an alias shares the block of what it aliases: two resources, each tagged
		"internal/service/elbv2/load_balancer.go": `package elbv2

import (
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
)

// @SDKResource("aws_alb", name="Load Balancer")
// @SDKResource("aws_lb", name="Load Balancer")
// @Tags(identifierAttribute="arn")
func resourceLoadBalancer() *schema.Resource {
	return nil
}

// @SDKDataSource("aws_lb", name="Load Balancer")
func dataSourceLoadBalancer() *schema.Resource {
	return nil
}
`,
		// a framework resource and data source on aws-sdk-go v1 only, without tests
		"internal/service/sqs/queue_policy.go": `package sqs

import "github.com/aws/aws-sdk-go/service/sqs"

// @FrameworkResource("aws_sqs_queue_policy", name="Queue Policy")
// @Region(global=true)
type queuePolicyResource struct{}

// @FrameworkDataSource("aws_sqs_queue_policy", name="Queue Policy")
type queuePolicyDataSource struct{}
`,
		// list resources, an ephemeral and an action make a service a framework user but are not resource files
		"internal/service/ec2/vpc_list.go": `package ec2

// @SDKListResource("aws_vpc")
func vpcResourceAsListResource() {}
`,
		"internal/service/kms/secrets.go": `package kms

// @EphemeralResource("aws_kms_secrets", name="Secrets")
type secrets struct{}

// @Action("aws_kms_rotate", name="Rotate")
type rotate struct{}

// @FrameworkListResource("aws_kms_key")
type keyList struct{}
`,
		// outside the service packages nothing is classified
		"internal/provider/provider.go": "package provider\n\n// @SDKResource(\"aws_nothing\")\nfunc x() {}\n",
	}
	for name, body := range files {
		p := filepath.Join(src, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	sr := &results.SourceResult{}
	if err := walkTreeWith(src, sr, newAWSClassifier()); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct{ got, want int }{
		"framework (typed) resources":      {sr.TypedResources, 1},
		"plugin sdk (untyped) resources":   {sr.UntypedResources, 3}, // aws_vpc, aws_alb, aws_lb
		"framework data sources":           {sr.TypedDataSources, 1},
		"plugin sdk data sources":          {sr.UntypedDataSources, 1},
		"resource files":                   {sr.ResourceFilesTotal, 3},
		"resource files without tests":     {sr.ResourceFilesWithoutTests, 2},
		"services with resources":          {sr.ServicesWithResources, 4},  // ec2, elbv2, sqs, and kms through its framework kinds
		"services fully on framework":      {sr.ServicesFullyTyped, 1},     // sqs
		"services fully on plugin sdk":     {sr.ServicesFullyUntyped, 2},   // ec2, elbv2
		"services using plugin framework":  {sr.ServicesUsingFramework, 2}, // sqs, kms
		"services fully on list resources": {sr.ServicesFullyList, 1},      // ec2: one resource, one list resource
		"resource files importing v1":      {sr.SDKUsage[sdkAWSV1], 2},
		"resource files importing v2":      {sr.SDKUsage[sdkAWSV2], 2},
		"services still importing v1":      {sr.ServicesUsingSDK[sdkAWSV1], 2},
		"resources on v2 only":             {sr.SDKByKind["resource"][sdkAWSV2], 1},
		"resources on both":                {sr.SDKByKind["resource"][sdkBoth], 2},
		"resources on v1 only":             {sr.SDKByKind["resource"][sdkAWSV1], 1},
		"data sources on both":             {sr.SDKByKind["data_source"][sdkBoth], 1},
		"list resources":                   {sr.SDKByKind["list"][sdkNone], 2},
		"ephemerals":                       {sr.SDKByKind["ephemeral"][sdkNone], 1},
		"action kinds":                     {sr.SDKByKind[kindAction][sdkNone], 1},
		"tagged resources":                 {sr.Annotations["resource.Tags"], 3}, // aws_vpc, and both aliases
		"aliases declared":                 {sr.Annotations["resource.SDKResource"], 3},
		"region exceptions":                {sr.Annotations["resource.Region"], 1},
		"framework list resources":         {sr.Annotations["list.FrameworkListResource"], 1},
		"plugin sdk list resources":        {sr.Annotations["list.SDKListResource"], 1},
		"undeclared annotations ignored":   {sr.Annotations["resource.NotAKind"], 0},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", name, c.got, c.want)
		}
	}
}
