// Package version says which pug release a binary was built from.
package version

// Release is the pug release the binary was built from, such as 0.0.72, set at
// link time with -ldflags "-X github.com/pug-sh/pug/internal/version.Release=0.0.72".
// It is empty when built from source without that flag.
var Release string
