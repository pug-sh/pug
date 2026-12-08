package sdkcompat

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"testing"
)

var devStack = flag.Bool("dev-stack", false, "run TestDevStack: a local pug for SDK check scripts, until interrupted")

// TestDevStack gives an SDK script author a local pug with a fresh project and keys:
//
//	GOFLAGS=-trimpath=false go test ./internal/sdkcompat -run TestDevStack -dev-stack -timeout 0 -v
//
// It prints the three settings sdkcheck reads, then runs until interrupted. An interrupt ends the
// test normally, so its cleanups stop the binaries and drop the test's databases.
func TestDevStack(t *testing.T) {
	if !*devStack {
		t.Skip("run with -dev-stack")
	}
	st := startStack(t)
	p := st.newProject(t)
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Bare lines on stdout, not t.Log, whose prefix would get in the way of copying them.
	fmt.Printf("PUG_CHECK_UPSTREAM=%s\nPUG_CHECK_PUBLIC_KEY=%s\nPUG_CHECK_PRIVATE_KEY=%s\n",
		st.BaseURL, p.PublicKey, p.PrivateKey)
	<-ctx.Done()
}
