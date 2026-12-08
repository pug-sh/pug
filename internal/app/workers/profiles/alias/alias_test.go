package alias

import (
	"context"
	"testing"

	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	workerprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/workers/profiles/v1"
	"google.golang.org/protobuf/proto"
)

func TestHandleAlias_ValidationRejectsMissingFields(t *testing.T) {
	tests := []struct {
		name string
		msg  *workerprofilesv1.ProfileAliasMessage
	}{
		{
			name: "empty alias_id",
			msg: workerprofilesv1.ProfileAliasMessage_builder{
				ProfileId:  proto.String("p1"),
				ExternalId: proto.String("e1"),
				ProjectId:  proto.String("proj1"),
			}.Build(),
		},
		{
			name: "empty profile_id",
			msg: workerprofilesv1.ProfileAliasMessage_builder{
				AliasId:    proto.String("a1"),
				ExternalId: proto.String("e1"),
				ProjectId:  proto.String("proj1"),
			}.Build(),
		},
		{
			name: "empty external_id",
			msg: workerprofilesv1.ProfileAliasMessage_builder{
				AliasId:   proto.String("a1"),
				ProfileId: proto.String("p1"),
				ProjectId: proto.String("proj1"),
			}.Build(),
		},
		{
			name: "empty project_id",
			msg: workerprofilesv1.ProfileAliasMessage_builder{
				AliasId:    proto.String("a1"),
				ProfileId:  proto.String("p1"),
				ExternalId: proto.String("e1"),
			}.Build(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := proto.Marshal(tc.msg)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			err = handleAlias(context.Background(), nil, data)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !natsworker.IsPermanentError(err) {
				t.Errorf("expected PermanentError, got %T: %v", err, err)
			}
		})
	}
}

func TestHandleAlias_ValidationRejectsCorruptData(t *testing.T) {
	err := handleAlias(context.Background(), nil, []byte("not-proto"))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !natsworker.IsPermanentError(err) {
		t.Errorf("expected PermanentError, got %T: %v", err, err)
	}
}
