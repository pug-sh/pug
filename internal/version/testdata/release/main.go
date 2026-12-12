// Command release prints version.Release, for TestReleaseIsStampedAtBuild to
// link with the Dockerfile's -X flag.
package main

import (
	"fmt"

	"github.com/pug-sh/pug/internal/version"
)

func main() { fmt.Print(version.Release) }
