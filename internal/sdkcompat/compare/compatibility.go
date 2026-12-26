package compare

import (
	"fmt"
	"maps"
	"slices"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/checkcompat"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

// compatibility holds the candidate's CheckCompatibility answer to what the SDK asked. Each
// package its request requires must be served or deprecated, at the minor it needs or a later
// one: the SDK holds everything that needs any other, so that fails whatever hosted answered. A
// package the request doesn't name, and the server's version, change nothing the SDK does.
func compatibility(m protoreflect.MethodDescriptor, r *protoset.Registry, asked capture.Request, hosted, got protoreflect.Message) ([]string, error) {
	msgs, err := r.Request(m, asked)
	if err != nil {
		return nil, err
	}
	requires, err := checkcompat.Requires(merge(m.Input(), msgs))
	if err != nil {
		return nil, err
	}
	hostedPkgs, _, err := checkcompat.Answer(hosted)
	if err != nil {
		return nil, err
	}
	gotPkgs, _, err := checkcompat.Answer(got)
	if err != nil {
		return nil, err
	}
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(requires)) {
		need := requires[name]
		h, hostedLists := hostedPkgs[name]
		g, gotLists := gotPkgs[name]
		if checkcompat.Judge(need, g, gotLists) != checkcompat.Runs {
			problems = append(problems, fmt.Sprintf("hosted answered %s, which the SDK needs at minor %d or later; the candidate answered %s",
				entry(name, h, hostedLists), need, entry(name, g, gotLists)))
		}
	}
	return problems, nil
}

// entry is what a server answered for a package, as a problem says it.
func entry(name string, p checkcompat.Package, listed bool) string {
	switch checkcompat.Judge(p.Minor, p, listed) { // at its own minor, only an unlisted one is Older
	case checkcompat.Runs:
		return fmt.Sprintf("%s at minor %d", name, p.Minor)
	case checkcompat.Older:
		return "no " + name
	case checkcompat.Disabled:
		return name + " turned off"
	case checkcompat.Removed:
		return name + " removed"
	case checkcompat.Unknown:
	}
	return fmt.Sprintf("%s with status %d, which the SDK doesn't know", name, p.Status)
}
