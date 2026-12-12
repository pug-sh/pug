package seed

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/pug-sh/pug/internal/autoprop"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
)

// TestGeneratedKeysUseSDKSpellings checks that the seed and the demo worker
// spell each property key the way an SDK sends it, so the demo carries the
// keys real traffic does. An SDK sends a well-known event's typed fields under
// their JSON names (screenName, not screen_name) and its own auto properties
// in lowerCamel ($appVersion). The only snake_case auto keys are the ones the
// server adds itself, such as $bot_reason. A custom key that is no typed
// field, such as page_type, is the app's own name, and any spelling goes.
func TestGeneratedKeysUseSDKSpellings(t *testing.T) {
	typed := typedFieldsByKind(t)
	serverKeys := map[string]bool{
		autoprop.PropBotScore:        true,
		autoprop.PropVerifiedBot:     true,
		autoprop.PropBotReason:       true,
		autoprop.PropCrawlerCompany:  true,
		autoprop.PropCrawlerCategory: true,
		autoprop.PropCrawlerVerified: true,
		autoprop.PropStatusCode:      true,
	}
	// One line per kind and key, however many events carry it.
	misspelled := map[string]bool{}
	for _, events := range generatedEvents(t) {
		for _, e := range events {
			if fields, ok := typed[e.kind]; ok {
				for k := range e.customProperties {
					if fd := fields.ByName(protoreflect.Name(k)); fd != nil && fd.JSONName() != k {
						misspelled[fmt.Sprintf("%s: custom key %s is the proto name of %s; SDKs send %s", e.kind, k, fd.FullName(), fd.JSONName())] = true
					}
				}
			}
			for k := range e.autoProperties {
				if strings.Contains(k, "_") && !serverKeys[k] {
					misspelled[fmt.Sprintf("%s: auto key %s is snake_case, which only the server's own keys are", e.kind, k)] = true
				}
			}
		}
	}
	for _, m := range slices.Sorted(maps.Keys(misspelled)) {
		t.Error(m)
	}
}

// typedFieldsByKind maps each well-known event kind to the fields of its
// typed message, which SDKs send under their JSON names.
func typedFieldsByKind(t *testing.T) map[string]protoreflect.FieldDescriptors {
	t.Helper()
	kinds := map[string]protoreflect.FieldDescriptors{}
	protoregistry.GlobalFiles.RangeFilesByPackage("common.events.v1", func(fd protoreflect.FileDescriptor) bool {
		msgs := fd.Messages()
		for i := range msgs.Len() {
			md := msgs.Get(i)
			if kind, _ := proto.GetExtension(md.Options(), commoneventsv1.E_Kind).(string); kind != "" {
				kinds[kind] = md.Fields()
			}
		}
		return true
	})
	if len(kinds) == 0 {
		t.Fatal("no well-known event kinds are registered")
	}
	return kinds
}
