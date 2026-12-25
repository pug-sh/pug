// Package wellknown reads pug's catalog of well-known events: the messages of
// proto/common/events/v1.
package wellknown

import (
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
)

// Events returns the message of each well-known event by the event's kind. Its
// fields are the event's typed properties, which SDKs send under their JSON names.
func Events() map[string]protoreflect.MessageDescriptor {
	events := map[string]protoreflect.MessageDescriptor{}
	protoregistry.GlobalFiles.RangeFilesByPackage("common.events.v1", func(fd protoreflect.FileDescriptor) bool {
		msgs := fd.Messages()
		for i := range msgs.Len() {
			md := msgs.Get(i)
			if kind, _ := proto.GetExtension(md.Options(), commoneventsv1.E_Kind).(string); kind != "" {
				events[kind] = md
			}
		}
		return true
	})
	return events
}
