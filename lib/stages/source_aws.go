package stages

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/katbyte/tf-provider-profile/lib/provider"
	"github.com/katbyte/tf-provider-profile/lib/results"
)

// aws declares each resource, data source, list resource, ephemeral and action with a comment block its code
// generator turns into the service package's registrations, so that block is what is read here rather than the code:
//
//	// @SDKResource("aws_vpc", name="VPC")
//	// @Tags(identifierAttribute="id")
//	// @IdentityAttribute("id")
//	func resourceVPC() *schema.Resource {
//
// A block usually declares one thing, but an alias shares the block of what it aliases (aws_alb above aws_lb) and a
// file can hold several blocks, so the declaring annotations are counted rather than blocks or files. Counted that
// way they match the schema's resources, data sources, list resources, ephemerals and actions exactly. Identity is
// the exception: not every identity was annotated as it was introduced (v6.0.0 annotates 109 against 341 in the
// schema, the rest wired in code), so identity coverage comes from the schema stage, which is exact for every
// provider, and the identity annotations only feed the tallies.
var (
	reAWSAnnotation = regexp.MustCompile(`^//\s*@([A-Za-z]+)`)
	reAWSImportV1   = regexp.MustCompile(`"github\.com/aws/aws-sdk-go/`)
	reAWSImportV2   = regexp.MustCompile(`"github\.com/aws/aws-sdk-go-v2/`)
)

// the annotation that declares each kind, and whether that is the framework (typed) or plugin-sdk (untyped) one
var awsKinds = map[string]struct {
	kind      string
	framework bool
}{
	"SDKResource":           {kindResource, false},
	"FrameworkResource":     {kindResource, true},
	"SDKDataSource":         {kindDataSource, false},
	"FrameworkDataSource":   {kindDataSource, true},
	"SDKListResource":       {kindList, false},
	"FrameworkListResource": {kindList, true},
	"EphemeralResource":     {kindEphemeral, true},
	"Action":                {kindAction, true},
}

// sdk families for aws: the provider finished moving off aws-sdk-go v1 in v6.0.0
const (
	sdkAWSV1 = "aws_sdk_go_v1"
	sdkAWSV2 = "aws_sdk_go_v2"
)

// how a provider declares its resources, which decides how the source stage reads its services
const (
	styleAWS   = "aws"
	styleAzure = "azure"
)

// sourceStyle is how a provider declares its resources: aws's annotations, or the constructors and typed sdk structs
// of azurerm and azuread, which is also the best guess for a provider tfpp does not know.
func sourceStyle(p *provider.Provider) string {
	if p.Name == styleAWS {
		return styleAWS
	}
	return styleAzure
}

func classifierFor(p *provider.Provider, src string, sr *results.SourceResult) treeClassifier {
	if sourceStyle(p) == styleAWS {
		return newAWSClassifier()
	}
	return newAzureClassifier(src, sr)
}

// awsDecl is one annotated block.
type awsDecl struct {
	kind        string // resource, data_source, list, ephemeral, action
	n           int    // how many it declares: the declaring annotation once per name, aliases included
	framework   bool
	annotations []string // every annotation of the block: what else it opts into (@Tags, @Region, @ArnIdentity, ...)
}

// awsFile is what one service file declares and which sdk it imports.
type awsFile struct {
	rel    string
	svc    string
	decls  []awsDecl
	v1, v2 bool
}

type awsClassifier struct {
	files []*awsFile
	tests map[string]bool
}

func newAWSClassifier() *awsClassifier { return &awsClassifier{tests: map[string]bool{}} }

func (a *awsClassifier) testFile(rel string) { a.tests[filepath.ToSlash(rel)] = true }

// awsDecls reads the annotated comment blocks of a file. A block is a run of // lines; it declares something when
// one of its annotations names a kind.
func awsDecls(b []byte) []awsDecl {
	var out []awsDecl
	var block []string
	flush := func() {
		if len(block) == 0 {
			return
		}
		d := awsDecl{}
		for _, name := range block {
			if k, ok := awsKinds[name]; ok {
				if d.kind == "" {
					d.kind, d.framework = k.kind, k.framework
				}
				if k.kind == d.kind && k.framework == d.framework {
					d.n++
				}
			}
		}
		if d.kind != "" {
			d.annotations = block
			out = append(out, d)
		}
		block = nil
	}
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("//")) {
			flush()
			continue
		}
		if m := reAWSAnnotation.FindSubmatch(line); m != nil {
			block = append(block, string(m[1]))
		}
	}
	flush()
	return out
}

func (a *awsClassifier) serviceFile(rel string, b []byte) {
	rel = filepath.ToSlash(rel)
	f := &awsFile{rel: rel, decls: awsDecls(b), v1: reAWSImportV1.Match(b), v2: reAWSImportV2.Match(b)}
	if parts := strings.Split(rel, "/"); len(parts) > 2 {
		f.svc = parts[2]
	}
	a.files = append(a.files, f)
}

func (a *awsClassifier) finish(sr *results.SourceResult) {
	type svcState struct {
		files, sdk, framework, v1, resources, lists, frames int
	}
	services := map[string]*svcState{}
	sr.SDKUsage, sr.SDKByKind, sr.ServicesUsingSDK, sr.Annotations = map[string]int{}, map[string]map[string]int{}, map[string]int{}, map[string]int{}

	for _, f := range a.files {
		if len(f.decls) == 0 {
			continue
		}
		// one sdk class per file, the same way the azure split works: modern, legacy, both or neither
		class := sdkNone
		switch {
		case f.v1 && f.v2:
			class = sdkBoth
		case f.v1:
			class = sdkAWSV1
		case f.v2:
			class = sdkAWSV2
		}
		st := services[f.svc]
		if st == nil {
			st = &svcState{}
			services[f.svc] = st
		}
		isResourceFile := false
		for _, d := range f.decls {
			// an annotation on a block of aliases applies to each of them; the declaring ones are already one per alias
			for _, name := range d.annotations {
				if _, declares := awsKinds[name]; declares {
					sr.Annotations[d.kind+"."+name]++
				} else {
					sr.Annotations[d.kind+"."+name] += d.n
				}
			}
			if sr.SDKByKind[d.kind] == nil {
				sr.SDKByKind[d.kind] = map[string]int{}
			}
			sr.SDKByKind[d.kind][class] += d.n
			if d.framework {
				st.frames += d.n
			}
			switch d.kind {
			case kindResource:
				isResourceFile = true
				st.resources += d.n
				if d.framework {
					sr.TypedResources += d.n
					st.framework += d.n
				} else {
					sr.UntypedResources += d.n
					st.sdk += d.n
				}
			case kindDataSource:
				isResourceFile = true
				if d.framework {
					sr.TypedDataSources += d.n
					st.framework += d.n
				} else {
					sr.UntypedDataSources += d.n
					st.sdk += d.n
				}
			case kindList:
				st.lists += d.n
			}
		}
		if !isResourceFile {
			continue
		}
		st.files++
		sr.ResourceFilesTotal++
		if !a.tests[strings.TrimSuffix(f.rel, ".go")+"_test.go"] {
			sr.ResourceFilesWithoutTests++
		}
		if f.v1 {
			sr.SDKUsage[sdkAWSV1]++
			st.v1++
		}
		if f.v2 {
			sr.SDKUsage[sdkAWSV2]++
		}
	}

	for _, st := range services {
		if st.files == 0 && st.frames == 0 {
			continue
		}
		sr.ServicesWithResources++
		if st.files > 0 && st.sdk == 0 {
			sr.ServicesFullyTyped++
		}
		if st.files > 0 && st.framework == 0 {
			sr.ServicesFullyUntyped++
		}
		if st.frames > 0 {
			sr.ServicesUsingFramework++
		}
		if st.resources > 0 && st.lists >= st.resources {
			sr.ServicesFullyList++
		}
		if st.v1 > 0 {
			sr.ServicesUsingSDK[sdkAWSV1]++
		}
	}
}
