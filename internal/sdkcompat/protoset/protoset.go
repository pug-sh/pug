// Package protoset keeps the protobuf descriptors a capture was made with, so it can still be
// decoded after pug's own protos have moved on, and decodes a capture's messages with them.
package protoset

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
)

const descriptorsFile = "descriptors.binpb.gz"

// FromFiles returns fds and every file they import, transitively, sorted by name.
func FromFiles(fds ...protoreflect.FileDescriptor) *descriptorpb.FileDescriptorSet {
	files := map[string]*descriptorpb.FileDescriptorProto{}
	var add func(fd protoreflect.FileDescriptor)
	add = func(fd protoreflect.FileDescriptor) {
		if _, ok := files[fd.Path()]; ok {
			return
		}
		files[fd.Path()] = protodesc.ToFileDescriptorProto(fd)
		imports := fd.Imports()
		for i := range imports.Len() {
			add(imports.Get(i).FileDescriptor)
		}
	}
	for _, fd := range fds {
		add(fd)
	}
	return sortedSet(files)
}

// Prune keeps the files of full that define each procedure's service, and every file they
// import, transitively. A procedure full doesn't define is an error.
func Prune(full *descriptorpb.FileDescriptorSet, procedures []string) (*descriptorpb.FileDescriptorSet, error) {
	r, err := NewRegistry(full)
	if err != nil {
		return nil, err
	}
	byName := map[string]*descriptorpb.FileDescriptorProto{}
	for _, f := range full.GetFile() {
		byName[f.GetName()] = f
	}
	kept := map[string]*descriptorpb.FileDescriptorProto{}
	var keep func(fd protoreflect.FileDescriptor)
	keep = func(fd protoreflect.FileDescriptor) {
		if _, ok := kept[fd.Path()]; ok {
			return
		}
		kept[fd.Path()] = byName[fd.Path()]
		imports := fd.Imports()
		for i := range imports.Len() {
			keep(imports.Get(i).FileDescriptor)
		}
	}
	for _, p := range procedures {
		m, err := r.Method(p)
		if err != nil {
			return nil, err
		}
		keep(m.ParentFile())
	}
	return sortedSet(kept), nil
}

func sortedSet(files map[string]*descriptorpb.FileDescriptorProto) *descriptorpb.FileDescriptorSet {
	set := &descriptorpb.FileDescriptorSet{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		set.File = append(set.File, files[name])
	}
	return set
}

// Save writes set to dir/descriptors.binpb.gz. The bytes depend only on the files in the set,
// not their order, so captures made from one proto commit share one git blob.
func Save(dir string, set *descriptorpb.FileDescriptorSet) error {
	files := slices.Clone(set.GetFile())
	slices.SortFunc(files, func(a, b *descriptorpb.FileDescriptorProto) int {
		return strings.Compare(a.GetName(), b.GetName())
	})
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(&descriptorpb.FileDescriptorSet{File: files})
	if err != nil {
		return fmt.Errorf("encode descriptors: %w", err)
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression) // a zero header: no name, no time
	if err != nil {
		return fmt.Errorf("compress descriptors: %w", err)
	}
	if _, err := zw.Write(b); err != nil {
		return fmt.Errorf("compress descriptors: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("compress descriptors: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, descriptorsFile), buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("write descriptors: %w", err)
	}
	return nil
}

// Load reads the descriptors Save wrote to dir.
func Load(dir string) (*Registry, error) {
	path := filepath.Join(dir, descriptorsFile)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("load descriptors: %w", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("load descriptors %s: %w", path, err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("load descriptors %s: %w", path, err)
	}
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &set); err != nil {
		return nil, fmt.Errorf("load descriptors %s: %w", path, err)
	}
	return NewRegistry(&set)
}

// Procedures lists the paths c's requests went to, sorted, each once.
func Procedures(c *capture.Capture) []string {
	var ps []string
	for _, e := range c.Exchanges {
		ps = append(ps, e.Request.Path)
	}
	slices.Sort(ps)
	return slices.Compact(ps)
}
