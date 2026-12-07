package protoset

import (
	"encoding/base64"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
)

// Registry decodes the messages of one descriptor set.
type Registry struct {
	files *protoregistry.Files
	types *dynamicpb.Types
}

func NewRegistry(set *descriptorpb.FileDescriptorSet) (*Registry, error) {
	files, err := protodesc.NewFiles(set)
	if err != nil {
		return nil, fmt.Errorf("load descriptors: %w", err)
	}
	return &Registry{files: files, types: dynamicpb.NewTypes(files)}, nil
}

// Method finds a procedure, "/package.Service/Method".
func (r *Registry) Method(procedure string) (protoreflect.MethodDescriptor, error) {
	service, name, ok := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	if !ok || name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("%s is not a procedure", procedure)
	}
	d, err := r.files.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		return nil, fmt.Errorf("no service for %s: %w", procedure, err)
	}
	sd, ok := d.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, fmt.Errorf("%s: %s is not a service", procedure, service)
	}
	m := sd.Methods().ByName(protoreflect.Name(name))
	if m == nil {
		return nil, fmt.Errorf("%s: %s has no method %s", procedure, service, name)
	}
	return m, nil
}

// Request decodes the messages a request carried: one for a unary call, one per frame for a
// stream, and none for a CORS preflight.
func (r *Registry) Request(m protoreflect.MethodDescriptor, req capture.Request) ([]*dynamicpb.Message, error) {
	switch req.Method {
	case http.MethodOptions:
		return nil, nil
	case http.MethodGet:
		msg, err := r.getMessage(m.Input(), req.Query)
		if err != nil {
			return nil, err
		}
		return []*dynamicpb.Message{msg}, nil
	}
	return r.decode(m.Input(), req.Header, req.Body)
}

// Response decodes the messages a success answer carried. Any other answer, an error or a
// preflight's, carries none of the method's output and gives no messages.
func (r *Registry) Response(m protoreflect.MethodDescriptor, resp capture.Response) ([]*dynamicpb.Message, error) {
	if !success(resp) {
		return nil, nil
	}
	return r.decode(m.Output(), resp.Header, resp.Body)
}

// success reports whether resp is a Connect success: HTTP 200 and no error, not even in a
// stream's end-stream frame.
func success(resp capture.Response) bool {
	return resp.Status == http.StatusOK && capture.Code(resp.Status, resp.Header, resp.Body) == ""
}

// getMessage reads a Connect GET request's message from its query.
func (r *Registry) getMessage(md protoreflect.MessageDescriptor, query string) (*dynamicpb.Message, error) {
	q, err := url.ParseQuery(query)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	data := []byte(q.Get("message"))
	if q.Get("base64") == "1" {
		// URL-safe base64, with its padding optional.
		if data, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(q.Get("message"), "=")); err != nil {
			return nil, fmt.Errorf("query message: %w", err)
		}
	}
	if c := q.Get("compression"); c != "" {
		if data, err = capture.Decompress(c, data); err != nil {
			return nil, fmt.Errorf("query message: %w", err)
		}
	}
	switch enc := q.Get("encoding"); enc {
	case "proto":
		return r.unmarshal(md, false, data)
	case "json":
		return r.unmarshal(md, true, data)
	default:
		return nil, fmt.Errorf("unsupported query encoding %q", enc)
	}
}

// decode reads a body by its Content-Type: application/proto or application/json for one
// message, application/connect+proto or application/connect+json for a stream's frames.
func (r *Registry) decode(md protoreflect.MessageDescriptor, h http.Header, body []byte) ([]*dynamicpb.Message, error) {
	b, err := capture.DecodeBody(h, body)
	if err != nil {
		return nil, err
	}
	ct := h.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return nil, fmt.Errorf("content type %q: %w", ct, err)
	}
	switch mediaType {
	case "application/proto", "application/json":
		msg, err := r.unmarshal(md, mediaType == "application/json", b)
		if err != nil {
			return nil, err
		}
		return []*dynamicpb.Message{msg}, nil
	case "application/connect+proto", "application/connect+json":
		frames, err := capture.SplitEnvelopes(b)
		if err != nil {
			return nil, err
		}
		var msgs []*dynamicpb.Message
		for i, f := range frames {
			if f.Flags&capture.FlagEndStream != 0 {
				continue // JSON trailers, not a message
			}
			data := f.Data
			if f.Flags&capture.FlagCompressed != 0 {
				if data, err = capture.Decompress(h.Get("Connect-Content-Encoding"), data); err != nil {
					return nil, fmt.Errorf("frame %d: %w", i, err)
				}
			}
			msg, err := r.unmarshal(md, mediaType == "application/connect+json", data)
			if err != nil {
				return nil, fmt.Errorf("frame %d: %w", i, err)
			}
			msgs = append(msgs, msg)
		}
		return msgs, nil
	default:
		return nil, fmt.Errorf("unsupported content type %q", ct)
	}
}

// unmarshal decodes one message as connect-go's codecs do, JSON discarding unknown fields.
func (r *Registry) unmarshal(md protoreflect.MessageDescriptor, asJSON bool, b []byte) (*dynamicpb.Message, error) {
	msg := dynamicpb.NewMessage(md)
	var err error
	if asJSON {
		err = protojson.UnmarshalOptions{Resolver: r.types, DiscardUnknown: true}.Unmarshal(b, msg)
	} else {
		err = proto.UnmarshalOptions{Resolver: r.types}.Unmarshal(b, msg)
	}
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", md.FullName(), err)
	}
	return msg, nil
}
