package protocol_test

import (
	"fmt"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
)

// Hello's request rules bound sizes and nothing else: a future SDK may send any
// shape within them, and Hello must still answer it.
func TestHelloRequestSizes(t *testing.T) {
	requires := func(n, keyLen int) map[string]uint32 {
		m := make(map[string]uint32, n)
		for i := range n {
			m[fmt.Sprintf("%0*d", keyLen, i)] = 1
		}
		return m
	}
	valid := []*protocolv1.HelloRequest{
		{},
		protocolv1.HelloRequest_builder{Sdk: proto.String(strings.Repeat("s", 64)), SdkVersion: proto.String(strings.Repeat("v", 64))}.Build(),
		protocolv1.HelloRequest_builder{Requires: requires(64, 128)}.Build(),
	}
	for i, req := range valid {
		if err := protovalidate.Validate(req); err != nil {
			t.Errorf("valid[%d]: %v", i, err)
		}
	}
	invalid := map[string]*protocolv1.HelloRequest{
		"sdk over 64":         protocolv1.HelloRequest_builder{Sdk: proto.String(strings.Repeat("s", 65))}.Build(),
		"sdk_version over 64": protocolv1.HelloRequest_builder{SdkVersion: proto.String(strings.Repeat("v", 65))}.Build(),
		"65 requires":         protocolv1.HelloRequest_builder{Requires: requires(65, 8)}.Build(),
		"key over 128":        protocolv1.HelloRequest_builder{Requires: requires(1, 129)}.Build(),
	}
	for name, req := range invalid {
		if err := protovalidate.Validate(req); err == nil {
			t.Errorf("%s: validated, want a size error", name)
		}
	}
}
