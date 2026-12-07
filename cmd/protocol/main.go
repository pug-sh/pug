// Command protocol keeps the minor of each SDK-facing proto package. make rpc
// runs it on an image of proto/ that buf build wrote: it digests each package's
// contract, raises a package's minor by one when its digest differs from
// protocol.json at the base commit, and writes protocol.json and
// proto/public/protocol/v1/table.proto (docs/architecture/protocol.md).
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/pug-sh/pug/internal/protover"
)

const (
	lockPath  = "protocol.json"
	tablePath = "proto/public/protocol/v1/table.proto"
	// protocolFile is the file table.proto extends, whose edition and Go
	// package the table copies.
	protocolFile = "public/protocol/v1/protocol.proto"
	// fetchHint ends every error about the base commit: a missing or stale
	// origin/main is the usual cause, and fetching it is the fix.
	fetchHint = "run git fetch origin main && make rpc"
)

func main() {
	image := flag.String("image", "", "an image of proto/, as buf build --as-file-descriptor-set writes it")
	base := flag.String("base", "", "the commit whose protocol.json the minors count from")
	dir := flag.String("dir", ".", "the repository root")
	flag.Parse()
	if *image == "" {
		fail(errors.New("-image is required"))
	}
	if err := run(context.Background(), *dir, *image, *base, os.Stdout); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "protocol: %v\n", err)
	os.Exit(1)
}

// run digests the packages of the image at imagePath, counts their minors
// against protocol.json at base, writes protocol.json and table.proto under
// dir, and prints each minor that differs from base's.
func run(ctx context.Context, dir, imagePath, base string, out io.Writer) error {
	b, err := os.ReadFile(imagePath)
	if err != nil {
		return err
	}
	set := &descriptorpb.FileDescriptorSet{}
	if err := proto.Unmarshal(b, set); err != nil {
		return fmt.Errorf("reading the image %s: %w", imagePath, err)
	}
	files, err := protodesc.NewFiles(set)
	if err != nil {
		return fmt.Errorf("the image %s: %w", imagePath, err)
	}

	current := protover.Lock{}
	switch b, err := os.ReadFile(filepath.Join(dir, lockPath)); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if current, err = protover.ParseLock(b); err != nil {
			return fmt.Errorf("%s: %w", lockPath, err)
		}
	}
	baseLock, err := readBase(ctx, dir, base)
	if err != nil {
		return err
	}

	internal := map[protoreflect.FullName]bool{}
	for pkg, e := range current.Packages {
		for _, name := range e.Internal {
			internal[protoreflect.FullName(pkg+"."+name)] = true
		}
	}
	packages := protover.Packages(files)
	found := map[string]protover.Contract{}
	for _, pkg := range slices.Sorted(maps.Keys(packages)) {
		if err := protover.CheckInternal(files, pkg, current.Packages[string(pkg)].Internal); err != nil {
			return err
		}
		digest, err := protover.Digest(files, pkg, internal)
		if err != nil {
			return fmt.Errorf("digesting %s: %w", pkg, err)
		}
		found[string(pkg)] = protover.Contract{Digest: digest, Deprecated: packages[pkg]}
	}
	lock, err := protover.Update(baseLock, current, found)
	if err != nil {
		return err
	}

	i := slices.IndexFunc(set.GetFile(), func(f *descriptorpb.FileDescriptorProto) bool { return f.GetName() == protocolFile })
	if i < 0 {
		return fmt.Errorf("the image has no %s", protocolFile)
	}
	fdp := set.GetFile()[i]
	edition := strings.TrimPrefix(fdp.GetEdition().String(), "EDITION_")
	if err := writeIfChanged(filepath.Join(dir, lockPath), lock.Marshal()); err != nil {
		return err
	}
	if err := writeIfChanged(filepath.Join(dir, tablePath), protover.RenderTable(lock, edition, fdp.GetOptions().GetGoPackage())); err != nil {
		return err
	}

	for _, name := range slices.Sorted(maps.Keys(lock.Packages)) {
		minor := lock.Packages[name].Minor
		switch b, ok := baseLock.Packages[name]; {
		case !ok:
			fmt.Fprintf(out, "%s: minor %d (new)\n", name, minor)
		case b.Minor != minor:
			fmt.Fprintf(out, "%s: minor %d (main has %d)\n", name, minor, b.Minor)
		}
	}
	return nil
}

// readBase reads protocol.json at rev, the commit the minors count from. A
// commit from before protocol.json existed versions nothing, so every package
// starts at minor 1.
func readBase(ctx context.Context, dir, rev string) (protover.Lock, error) {
	if rev == "" {
		return protover.Lock{}, fmt.Errorf("no base commit to count minors from (the merge base with origin/main, or PROTOCOL_BASE): %s", fetchHint)
	}
	if err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "--quiet", rev+"^{commit}").Run(); err != nil {
		return protover.Lock{}, fmt.Errorf("base %q is not a commit in this checkout: %s", rev, fetchHint)
	}
	if err := exec.CommandContext(ctx, "git", "-C", dir, "cat-file", "-e", rev+":"+lockPath).Run(); err != nil {
		return protover.Lock{}, nil
	}
	b, err := exec.CommandContext(ctx, "git", "-C", dir, "show", rev+":"+lockPath).Output()
	if err != nil {
		return protover.Lock{}, fmt.Errorf("reading %s at %s: %w", lockPath, rev, err)
	}
	lock, err := protover.ParseLock(b)
	if err != nil {
		return protover.Lock{}, fmt.Errorf("%s at %s: %w", lockPath, rev, err)
	}
	return lock, nil
}

// writeIfChanged writes b to path unless the file already holds it, so a run
// that changes nothing leaves the files' times alone.
func writeIfChanged(path string, b []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, b) {
		return nil
	}
	return os.WriteFile(path, b, 0o600)
}
