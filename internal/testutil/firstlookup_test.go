package testutil

import (
	"net"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
)

// lookupChildEnv marks the child process TestMainLooksUpANameFirst runs.
const lookupChildEnv = "PUG_TESTUTIL_LOOKUP_CHILD"

// On Linux, net builds the locks its resolver takes at the process's first lookup, and one
// built inside a synctest bubble belongs to it: the next lookup outside the bubble kills the
// process. The check runs in a child, so that the bubble's lookup is the first any test
// makes and only Main can have looked a name up before it.
func TestMainLooksUpANameFirst(t *testing.T) {
	if os.Getenv(lookupChildEnv) == "1" {
		synctest.Test(t, func(t *testing.T) {
			_, _ = net.DefaultResolver.LookupHost(t.Context(), "localhost")
		})
		_, _ = net.DefaultResolver.LookupHost(t.Context(), "localhost")
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainLooksUpANameFirst$")
	cmd.Env = append(os.Environ(), lookupChildEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("a lookup inside a synctest bubble, then one outside it: %v\n%s", err, out)
	}
}
